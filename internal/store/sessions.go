package store

import (
	"container/heap"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/zencefilefendi/mnemosyne/internal/model"
)

const sessionColumns = `s.id, s.harness, s.source_session_id, s.harness_version, s.adapter_version, s.working_directory, s.started_at, s.ended_at, s.exit_code, (SELECT count(*) FROM events e WHERE e.session_id = s.id)`

type scanner interface{ Scan(...any) error }

func scanSession(row scanner) (model.Session, error) {
	var session model.Session
	var exit sql.NullInt64
	err := row.Scan(&session.ID, &session.Harness, &session.SourceSessionID, &session.HarnessVersion, &session.AdapterVersion, &session.WorkingDirectory, &session.StartedAt, &session.EndedAt, &exit, &session.EventCount)
	if err != nil {
		return model.Session{}, err
	}
	if exit.Valid {
		value := int(exit.Int64)
		session.ExitCode = &value
	}
	return session, nil
}

func validTimestamp(value string) bool {
	_, err := time.Parse(time.RFC3339Nano, value)
	return err == nil
}

func validateSession(session model.Session) error {
	if strings.TrimSpace(session.ID) == "" || strings.TrimSpace(session.Harness) == "" || strings.TrimSpace(session.AdapterVersion) == "" {
		return fmt.Errorf("session ID, harness, and adapter version are required: %w", model.ErrInvalid)
	}
	if session.StartedAt != "" && !validTimestamp(session.StartedAt) {
		return fmt.Errorf("invalid session start timestamp: %w", model.ErrInvalid)
	}
	if session.EndedAt != "" && !validTimestamp(session.EndedAt) {
		return fmt.Errorf("invalid session end timestamp: %w", model.ErrInvalid)
	}
	if session.EndedAt == "" && session.ExitCode != nil {
		return fmt.Errorf("session exit code requires an end timestamp: %w", model.ErrInvalid)
	}
	return nil
}

func insertSession(ctx context.Context, tx *sql.Tx, session model.Session) error {
	if session.StartedAt == "" {
		session.StartedAt = model.Now()
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO sessions (id, harness, source_session_id, harness_version, adapter_version, working_directory, started_at, ended_at, exit_code) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, session.ID, session.Harness, session.SourceSessionID, session.HarnessVersion, session.AdapterVersion, session.WorkingDirectory, session.StartedAt, session.EndedAt, session.ExitCode)
	if err != nil {
		return fmt.Errorf("insert capture session: %w", err)
	}
	return nil
}

func (s *Store) StartSession(ctx context.Context, session model.Session) error {
	if err := s.requireWritable(); err != nil {
		return err
	}
	if err := validateSession(session); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin session creation: %w", err)
	}
	defer tx.Rollback()
	existing, err := scanSession(tx.QueryRowContext(ctx, "SELECT "+sessionColumns+" FROM sessions s WHERE s.id = ?", session.ID))
	if err == nil {
		if existing.Harness != session.Harness || existing.SourceSessionID != session.SourceSessionID || existing.HarnessVersion != session.HarnessVersion || existing.AdapterVersion != session.AdapterVersion || existing.WorkingDirectory != session.WorkingDirectory || (session.StartedAt != "" && existing.StartedAt != session.StartedAt) {
			return fmt.Errorf("capture session identity already exists: %w", model.ErrConflict)
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("look up capture session: %w", err)
	}
	if err := insertSession(ctx, tx, session); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit capture session: %w", err)
	}
	return nil
}

func (s *Store) EndSession(ctx context.Context, id string, exitCode *int) error {
	if err := s.requireWritable(); err != nil {
		return err
	}
	return endSession(ctx, s.db, id, exitCode)
}

type executor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func endSession(ctx context.Context, db executor, id string, exitCode *int) error {
	return endSessionAt(ctx, db, id, exitCode, model.Now())
}

// endSessionAt records an end observed at a known time, such as a spooled
// SessionEnd whose receipt precedes its commit.
func endSessionAt(ctx context.Context, db executor, id string, exitCode *int, at string) error {
	if strings.TrimSpace(id) == "" {
		return fmt.Errorf("session ID is required: %w", model.ErrInvalid)
	}
	// Preserve the first observed end; retries must not rewrite history.
	result, err := db.ExecContext(ctx, `UPDATE sessions SET ended_at = CASE WHEN ended_at = '' THEN ? ELSE ended_at END, exit_code = CASE WHEN ended_at = '' THEN ? ELSE exit_code END WHERE id = ?`, at, exitCode, id)
	if err != nil {
		return fmt.Errorf("end capture session: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("inspect session end: %w", err)
	}
	if count == 0 {
		return fmt.Errorf("end capture session: %w", model.ErrNotFound)
	}
	return nil
}

func (s *Store) ResolveSourceSession(ctx context.Context, harness, sourceID string, newExecution bool, cwd string) (model.Session, error) {
	if err := s.requireWritable(); err != nil {
		return model.Session{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.Session{}, fmt.Errorf("begin source session resolution: %w", err)
	}
	defer tx.Rollback()
	id, err := resolveSourceID(ctx, tx, harness, sourceID, newExecution, cwd, "")
	if err != nil {
		return model.Session{}, err
	}
	session, err := scanSession(tx.QueryRowContext(ctx, "SELECT "+sessionColumns+" FROM sessions s WHERE id = ?", id))
	if err != nil {
		return model.Session{}, fmt.Errorf("read source execution: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return model.Session{}, fmt.Errorf("commit source session mapping: %w", err)
	}
	return session, nil
}

// Hook delivery only needs the ID. Counting every earlier event on each
// observation would make ingestion quadratic over a long execution.
func resolveSourceID(ctx context.Context, tx *sql.Tx, harness, sourceID string, newExecution bool, cwd, startedAt string) (string, error) {
	if startedAt == "" {
		startedAt = model.Now()
	}
	if strings.TrimSpace(harness) == "" || strings.TrimSpace(sourceID) == "" {
		return "", fmt.Errorf("harness and source session ID are required: %w", model.ErrInvalid)
	}
	if !newExecution {
		var id string
		err := tx.QueryRowContext(ctx, `SELECT s.id FROM sessions s JOIN source_sessions m ON m.session_id = s.id
			WHERE m.harness = ? AND m.source_session_id = ? AND s.ended_at = ''`, harness, sourceID).Scan(&id)
		if err == nil {
			return id, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", fmt.Errorf("resolve source session mapping: %w", err)
		}
	}
	session := model.Session{
		ID: model.NewID(), Harness: harness, SourceSessionID: sourceID,
		AdapterVersion: "1", WorkingDirectory: cwd, StartedAt: startedAt,
	}
	if err := insertSession(ctx, tx, session); err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO source_sessions (harness, source_session_id, session_id) VALUES (?, ?, ?) ON CONFLICT(harness, source_session_id) DO UPDATE SET session_id = excluded.session_id`, harness, sourceID, session.ID); err != nil {
		return "", fmt.Errorf("update source session mapping: %w", err)
	}
	return session.ID, nil
}

type chronologicalSession struct {
	session model.Session
	started time.Time
}

func (s chronologicalSession) before(other chronologicalSession) bool {
	if s.started.Equal(other.started) {
		return s.session.ID < other.session.ID
	}
	return s.started.Before(other.started)
}

// The oldest retained session is first, so bounded pages discard older rows
// without retaining the entire history. Parsed times preserve nanoseconds and
// compare offset timestamps by instant rather than their stored spelling.
type sessionHeap []chronologicalSession

func (h sessionHeap) Len() int           { return len(h) }
func (h sessionHeap) Less(i, j int) bool { return h[i].before(h[j]) }
func (h sessionHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *sessionHeap) Push(value any)    { *h = append(*h, value.(chronologicalSession)) }
func (h *sessionHeap) Pop() any {
	old := *h
	last := old[len(old)-1]
	old[len(old)-1] = chronologicalSession{}
	*h = old[:len(old)-1]
	return last
}

// Sessions lists executions newest first. Before is an exclusive session ID
// from a preceding page; its immutable start time and ID define the cursor.
func (s *Store) Sessions(ctx context.Context, limit int, before string) ([]model.Session, error) {
	if limit < 0 {
		return nil, fmt.Errorf("session limit must not be negative: %w", model.ErrInvalid)
	}
	var cursor chronologicalSession
	if before != "" {
		var started string
		if err := s.db.QueryRowContext(ctx, "SELECT started_at FROM sessions WHERE id = ?", before).Scan(&started); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, fmt.Errorf("session cursor: %w", model.ErrNotFound)
			}
			return nil, fmt.Errorf("read session cursor: %w", err)
		}
		timestamp, err := time.Parse(time.RFC3339Nano, started)
		if err != nil {
			return nil, fmt.Errorf("read session cursor timestamp: %w", err)
		}
		cursor.started = timestamp
		cursor.session.ID = before
	}
	rows, err := s.db.QueryContext(ctx, "SELECT "+sessionColumns+" FROM sessions s")
	if err != nil {
		return nil, fmt.Errorf("list capture sessions: %w", err)
	}
	defer rows.Close()
	selected := make(sessionHeap, 0)
	for rows.Next() {
		session, err := scanSession(rows)
		if err != nil {
			return nil, fmt.Errorf("read capture session: %w", err)
		}
		started, err := time.Parse(time.RFC3339Nano, session.StartedAt)
		if err != nil {
			return nil, fmt.Errorf("read capture session %q timestamp: %w", session.ID, err)
		}
		candidate := chronologicalSession{session: session, started: started}
		if before != "" && !candidate.before(cursor) {
			continue
		}
		if limit > 0 && len(selected) == limit {
			if selected[0].before(candidate) {
				selected[0] = candidate
				heap.Fix(&selected, 0)
			}
		} else if limit > 0 {
			heap.Push(&selected, candidate)
		} else {
			selected = append(selected, candidate)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("finish capture sessions: %w", err)
	}
	sort.Slice(selected, func(i, j int) bool { return selected[j].before(selected[i]) })
	sessions := make([]model.Session, len(selected))
	for i := range selected {
		sessions[i] = selected[i].session
	}
	return sessions, nil
}

func (s *Store) Session(ctx context.Context, id string) (model.Session, error) {
	if strings.TrimSpace(id) == "" {
		return model.Session{}, fmt.Errorf("session ID is required: %w", model.ErrInvalid)
	}
	session, err := scanSession(s.db.QueryRowContext(ctx, "SELECT "+sessionColumns+" FROM sessions s WHERE s.id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return model.Session{}, fmt.Errorf("read capture session: %w", model.ErrNotFound)
	}
	if err != nil {
		return model.Session{}, fmt.Errorf("read capture session: %w", err)
	}
	return session, nil
}
