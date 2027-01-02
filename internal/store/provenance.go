package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// ProvenanceStore holds session git provenance: for every working directory
// a harvested session's transcript reported, the credential-stripped origin
// remote URL and every distinct (branch, HEAD) pair observed there, each
// marked authored only when its HEAD first appeared during the session.
// A directory that is not a repository has a record with neither.
//
// Governing: SPEC-0007 REQ "Session Git Provenance"
type ProvenanceStore interface {
	// Record merges one sample into the record of (Harness, Session,
	// Workdir). The first sample fixes the directory's first HEAD; a later
	// sample adds a pair, marks it authored when its HEAD differs from that
	// first HEAD, and replaces the origin only with a non-empty one. It
	// never removes a pair, so a record outlives its working directory.
	Record(ctx context.Context, s Sample) error
	// Sessions returns every record, each with its pairs in first-seen
	// order.
	Sessions(ctx context.Context) ([]Session, error)
}

// Sample is one observation of a working directory, as git reported it.
type Sample struct {
	Harness string // the harness the session was attributed to
	Session string // the session's id in its transcript
	Adapter string // the harness's trajectory kind
	Workdir string // the working directory the transcript reports
	// Origin is the remote URL with credentials stripped; empty when the
	// repository has none or the directory is not a repository.
	Origin string
	// Branch is empty on a detached HEAD; Head is empty when the directory
	// has no commits or is not a repository.
	Branch string
	Head   string
	// At is when the directory was read.
	At time.Time
}

// Session is one recorded working directory.
type Session struct {
	Harness     string
	Session     string
	Adapter     string
	Workdir     string
	Origin      string
	FirstSeenAt time.Time
	LastSeenAt  time.Time
	Pairs       []Pair
}

// Pair is one distinct (branch, HEAD) a session's working directory showed.
type Pair struct {
	Branch      string
	Head        string
	Authored    bool
	FirstSeenAt time.Time
	LastSeenAt  time.Time
}

// sqliteProvenance is ProvenanceStore over the store's connection. Every
// write is one transaction; a read pool can read beside it under WAL.
type sqliteProvenance struct {
	db *sql.DB
}

const provenanceKey = `harness = ? AND session_id = ? AND workdir = ?`

// Governing: SPEC-0007 REQ "Session Git Provenance"
func (p *sqliteProvenance) Record(ctx context.Context, s Sample) error {
	if s.Harness == "" || s.Session == "" || s.Workdir == "" {
		return fmt.Errorf("store: provenance sample needs harness, session and workdir (harness %q, session %q, workdir %q)", s.Harness, s.Session, s.Workdir)
	}
	if err := validateHead(s.Head); err != nil {
		return err
	}
	at := s.At.Unix()
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: record provenance: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var origin, firstHead string
	err = tx.QueryRowContext(ctx, `SELECT origin, first_head FROM provenance_sessions WHERE `+provenanceKey,
		s.Harness, s.Session, s.Workdir).Scan(&origin, &firstHead)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		// The first sample decides what was already HEAD here.
		firstHead, origin = s.Head, s.Origin
		_, err = tx.ExecContext(ctx, `INSERT INTO provenance_sessions
			(harness, session_id, adapter, workdir, origin, first_head, first_seen_at, last_seen_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			s.Harness, s.Session, s.Adapter, s.Workdir, origin, firstHead, at, at)
	case err != nil:
		return fmt.Errorf("store: record provenance: %w", err)
	default:
		if s.Origin != "" {
			origin = s.Origin
		}
		_, err = tx.ExecContext(ctx, `UPDATE provenance_sessions SET origin = ?, last_seen_at = ? WHERE `+provenanceKey,
			origin, at, s.Harness, s.Session, s.Workdir)
	}
	if err != nil {
		return fmt.Errorf("store: record provenance: %w", err)
	}
	if s.Head != "" {
		authored := s.Head != firstHead
		_, err = tx.ExecContext(ctx, `INSERT INTO provenance_heads
			(harness, session_id, workdir, branch, head, authored, first_seen_at, last_seen_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (harness, session_id, workdir, branch, head) DO UPDATE SET
				last_seen_at = excluded.last_seen_at,
				authored = max(authored, excluded.authored)`,
			s.Harness, s.Session, s.Workdir, s.Branch, s.Head, authored, at, at)
		if err != nil {
			return fmt.Errorf("store: record provenance: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: record provenance: %w", err)
	}
	return nil
}

// validateHead refuses a HEAD that is not a SHA-1 or SHA-256 hex string:
// a pair's whole point is the commit it names.
func validateHead(head string) error {
	if head == "" {
		return nil
	}
	if len(head) != 40 && len(head) != 64 {
		return fmt.Errorf("store: provenance HEAD %q is not a commit id", head)
	}
	for i := 0; i < len(head); i++ {
		if c := head[i]; !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return fmt.Errorf("store: provenance HEAD %q is not a commit id", head)
		}
	}
	return nil
}

// Governing: SPEC-0007 REQ "Session Git Provenance"
func (p *sqliteProvenance) Sessions(ctx context.Context) ([]Session, error) {
	rows, err := p.db.QueryContext(ctx, `SELECT
			s.harness, s.session_id, s.adapter, s.workdir, s.origin, s.first_seen_at, s.last_seen_at,
			h.branch, h.head, h.authored, h.first_seen_at, h.last_seen_at
		FROM provenance_sessions s
		LEFT JOIN provenance_heads h ON h.harness = s.harness AND h.session_id = s.session_id AND h.workdir = s.workdir
		ORDER BY s.harness, s.session_id, s.workdir, h.first_seen_at, h.branch, h.head`)
	if err != nil {
		return nil, fmt.Errorf("store: read provenance: %w", err)
	}
	defer rows.Close()
	var out []Session
	for rows.Next() {
		var (
			s             Session
			first, last   int64
			branch, head  sql.NullString
			authored      sql.NullInt64
			hfirst, hlast sql.NullInt64
		)
		if err := rows.Scan(&s.Harness, &s.Session, &s.Adapter, &s.Workdir, &s.Origin, &first, &last,
			&branch, &head, &authored, &hfirst, &hlast); err != nil {
			return nil, fmt.Errorf("store: read provenance: %w", err)
		}
		s.FirstSeenAt, s.LastSeenAt = time.Unix(first, 0).UTC(), time.Unix(last, 0).UTC()
		if n := len(out); n == 0 || out[n-1].Harness != s.Harness || out[n-1].Session != s.Session || out[n-1].Workdir != s.Workdir {
			out = append(out, s)
		}
		if head.Valid {
			out[len(out)-1].Pairs = append(out[len(out)-1].Pairs, Pair{
				Branch: branch.String, Head: head.String, Authored: authored.Int64 != 0,
				FirstSeenAt: time.Unix(hfirst.Int64, 0).UTC(), LastSeenAt: time.Unix(hlast.Int64, 0).UTC(),
			})
		}
	}
	return out, rows.Err()
}
