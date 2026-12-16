package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/zencefilefendi/mnemosyne/internal/model"
	"github.com/zencefilefendi/mnemosyne/internal/redact"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

const schemaVersion = 7

// SchemaVersion is the database schema this build reads and writes.
const SchemaVersion = schemaVersion

// Store owns one SQLite connection. Separate processes coordinate through SQLite.
type Store struct {
	db       *sql.DB
	root     string
	path     string
	writable bool
	// redactor removes credentials before storage; nil when disabled by policy.
	redactor *redact.Redactor
	// projectID binds Merkle leaves to this project (writers only).
	projectID string
	stmtMu    sync.Mutex
	stmts     map[string]*sql.Stmt
}

// Retaining WAL sidecars lets later mode=ro readers open the database without
// creating sidecars, while still observing commits from concurrent writers.
type sqliteConnector struct {
	dsn          string
	writable     bool
	sqliteDriver sqlite.Driver
}

func (c *sqliteConnector) Driver() driver.Driver { return &c.sqliteDriver }

func (c *sqliteConnector) Connect(ctx context.Context) (driver.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	conn, err := c.sqliteDriver.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	if c.writable {
		if _, err := conn.(sqlite.FileControl).FileControlPersistWAL("main", 1); err != nil {
			conn.Close()
			return nil, fmt.Errorf("retain read-only WAL access: %w", err)
		}
	}
	return conn, nil
}

// Journal-mode transitions can return BUSY without invoking SQLite's busy
// handler when concurrent initializers are opening the same database. Only
// attempt this persistent change after validating ownership and schema.
func enableWAL(ctx context.Context, db *sql.DB) error {
	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var mode string
	err := db.QueryRowContext(waitCtx, "PRAGMA journal_mode = WAL").Scan(&mode)
	var sqliteErr *sqlite.Error
	if err != nil && errors.As(err, &sqliteErr) && sqliteErr.Code()&0xff == sqlite3.SQLITE_BUSY {
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-waitCtx.Done():
				return fmt.Errorf("wait for database journal mode: %w", errors.Join(waitCtx.Err(), err))
			case <-ticker.C:
				err = db.QueryRowContext(waitCtx, "PRAGMA journal_mode = WAL").Scan(&mode)
				if err == nil || !errors.As(err, &sqliteErr) || sqliteErr.Code()&0xff != sqlite3.SQLITE_BUSY {
					goto finished
				}
			}
		}
	}
finished:
	if err != nil {
		return fmt.Errorf("enable database WAL: %w", err)
	}
	if mode != "wal" {
		return fmt.Errorf("database did not enable WAL: %w", model.ErrInvalid)
	}
	return nil
}

func databasePath(root string) string { return filepath.Join(root, ".mnemo", "events.sqlite") }

func absoluteRoot(root string) (string, error) {
	if strings.TrimSpace(root) == "" {
		return "", fmt.Errorf("project root: %w", model.ErrInvalid)
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("resolve project root: %w", err)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("inspect project root: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("project root is not a directory: %w", model.ErrInvalid)
	}
	return abs, nil
}

func checkDatabaseFile(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("project database: %w", model.ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("inspect project database: %w", err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("project database is not a regular file: %w", model.ErrInvalid)
	}
	return nil
}

func connect(ctx context.Context, path string, writable bool) (*sql.DB, error) {
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(path)}
	q := u.Query()
	if writable {
		q.Set("mode", "rw")
		q.Set("_txlock", "immediate")
		// Keep reusable WAL sidecars, not their historical peak allocation.
		// SQLite applies this at journal reset; active readers remain safe.
		q.Add("_pragma", "journal_size_limit(4194304)")
	} else {
		q.Set("mode", "ro")
	}
	q.Add("_pragma", "busy_timeout(10000)")
	// Action and cost projections materialize CTEs into ephemeral tables. With
	// SQLite's 2 MiB default cache they spill to temporary files on every read
	// (profiled: two thirds of query time in write/read syscalls). Keep them in
	// memory (a per-connection setting).
	q.Add("_pragma", "temp_store(2)")
	// Full scans of a few-megabyte log otherwise re-read every page with a
	// pread syscall through the 2 MiB cache (profiled: most of report time).
	// Memory-mapped reads use the OS page cache directly; WAL keeps writes
	// conventional, so this changes no durability guarantee.
	if !writable {
		// Writers append and grow the file, which makes a mapping remap
		// repeatedly (profiled during import); only readers map.
		q.Add("_pragma", "mmap_size(268435456)")
	} else {
		// A large import transaction otherwise spills dirty pages to the WAL
		// and re-reads index pages through a 2 MiB cache (profiled). This is
		// a ceiling, not an allocation: a hook's tiny write never uses it.
		q.Add("_pragma", "cache_size(-131072)")
	}
	q.Add("_pragma", "foreign_keys(1)")
	q.Add("_pragma", "synchronous(FULL)")
	u.RawQuery = q.Encode()
	db := sql.OpenDB(&sqliteConnector{dsn: u.String(), writable: writable})
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("connect to database: %w", err)
	}
	return db, nil
}

// Init creates a private project database without modifying the project otherwise.
func Init(ctx context.Context, root string) (model.Project, error) {
	root, err := absoluteRoot(root)
	if err != nil {
		return model.Project{}, err
	}
	dir := filepath.Join(root, ".mnemo")
	if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return model.Project{}, fmt.Errorf("create mnemo directory: %w", err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return model.Project{}, fmt.Errorf("inspect mnemo directory: %w", err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return model.Project{}, fmt.Errorf("mnemo path is not a directory: %w", model.ErrInvalid)
	}
	path := databasePath(root)
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err == nil {
		if err = file.Close(); err != nil {
			return model.Project{}, fmt.Errorf("close new database file: %w", err)
		}
	} else if !errors.Is(err, os.ErrExist) {
		return model.Project{}, fmt.Errorf("create database file: %w", err)
	}
	if err := checkDatabaseFile(path); err != nil {
		return model.Project{}, err
	}
	db, err := connect(ctx, path, true)
	if err != nil {
		return model.Project{}, err
	}
	s := &Store{db: db, root: root, path: path, writable: true}
	defer s.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return model.Project{}, fmt.Errorf("begin initialization: %w", err)
	}
	defer tx.Rollback()
	var version int
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return model.Project{}, fmt.Errorf("read schema version: %w", err)
	}
	if version < 0 || version > schemaVersion {
		return model.Project{}, fmt.Errorf("unsupported database schema version %d: %w", version, model.ErrInvalid)
	}
	if version == 0 {
		var objects int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema WHERE name NOT LIKE 'sqlite_%'").Scan(&objects); err != nil {
			return model.Project{}, fmt.Errorf("inspect uninitialized schema: %w", err)
		}
		if objects != 0 {
			return model.Project{}, fmt.Errorf("database belongs to another application: %w", model.ErrInvalid)
		}
		// A new database is schema 1 plus every migration, in one
		// transaction: new and upgraded databases cannot diverge.
		if _, err := tx.ExecContext(ctx, schema); err != nil {
			return model.Project{}, fmt.Errorf("initialize database schema: %w: %w", model.ErrInvalid, err)
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO project (singleton, id, created_at) VALUES (1, ?, ?)", model.NewID(), model.Now()); err != nil {
			return model.Project{}, fmt.Errorf("initialize project identity: %w", err)
		}
		for v := 1; v < schemaVersion; v++ {
			if err := migrations[v](ctx, tx); err != nil {
				return model.Project{}, fmt.Errorf("initialize schema %d: %w", v+1, err)
			}
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", schemaVersion)); err != nil {
			return model.Project{}, fmt.Errorf("set schema version: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return model.Project{}, fmt.Errorf("commit initialization: %w", err)
	}
	if err := s.migrate(ctx); err != nil {
		return model.Project{}, err
	}
	// The SQL interface exists from the start, not only after a first write.
	if err := s.ensureViews(ctx); err != nil {
		return model.Project{}, err
	}
	// Create the redaction key with the project, before any capture.
	if _, err := loadRedactor(root, true); err != nil {
		return model.Project{}, err
	}
	if err := s.validateSchema(ctx); err != nil {
		return model.Project{}, err
	}
	if err := enableWAL(ctx, db); err != nil {
		return model.Project{}, err
	}
	if err := os.Chmod(dir, 0700); err != nil {
		return model.Project{}, fmt.Errorf("protect mnemo directory: %w", err)
	}
	if err := os.Chmod(path, 0600); err != nil {
		return model.Project{}, fmt.Errorf("protect database file: %w", err)
	}
	return s.Project(ctx)
}

// Discover returns the closest initialized ancestor, without creating anything.
func Discover(start string) (string, error) {
	if strings.TrimSpace(start) == "" {
		return "", fmt.Errorf("discovery start: %w", model.ErrInvalid)
	}
	root, err := filepath.Abs(start)
	if err != nil {
		return "", fmt.Errorf("resolve discovery start: %w", err)
	}
	if info, err := os.Stat(root); err == nil && !info.IsDir() {
		root = filepath.Dir(root)
	} else if err != nil {
		return "", fmt.Errorf("inspect discovery start: %w", err)
	}
	for {
		if err := checkDatabaseFile(databasePath(root)); err == nil {
			return root, nil
		} else if !errors.Is(err, model.ErrNotFound) {
			return "", err
		}
		parent := filepath.Dir(root)
		if parent == root {
			return "", fmt.Errorf("discover mnemo project: %w", model.ErrNotFound)
		}
		root = parent
	}
}

// Open never creates a missing database or migrates a schema.
func Open(ctx context.Context, root string, writable bool) (*Store, error) {
	root, err := absoluteRoot(root)
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(filepath.Join(root, ".mnemo"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("project mnemo directory: %w", model.ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("inspect mnemo directory: %w", err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("mnemo path is not a directory: %w", model.ErrInvalid)
	}
	path := databasePath(root)
	if err := checkDatabaseFile(path); err != nil {
		return nil, err
	}
	db, err := connect(ctx, path, writable)
	if err != nil {
		return nil, err
	}
	s := &Store{db: db, root: root, path: path, writable: writable}
	if writable {
		// Upgrades happen only through writers, which already accept that
		// they change the database; readers never modify it.
		if err := s.migrate(ctx); err != nil {
			s.Close()
			return nil, err
		}
		if s.redactor, err = loadRedactor(root, true); err != nil {
			s.Close()
			return nil, err
		}
		if err := s.ensureViews(ctx); err != nil {
			s.Close()
			return nil, err
		}
	}
	if err := s.validateSchema(ctx); err != nil {
		s.Close()
		return nil, err
	}
	if writable {
		if err := s.prepareWriterStatements(ctx); err != nil {
			s.Close()
			return nil, err
		}
		p, err := s.Project(ctx)
		if err != nil {
			s.Close()
			return nil, err
		}
		s.projectID = p.ID
	}
	if writable {
		if err := enableWAL(ctx, db); err != nil {
			s.Close()
			return nil, err
		}
	}
	return s, nil
}

func (s *Store) Close() error {
	s.stmtMu.Lock()
	for _, prepared := range s.stmts {
		prepared.Close()
	}
	s.stmts = nil
	s.stmtMu.Unlock()
	return s.db.Close()
}

func (s *Store) Project(ctx context.Context) (model.Project, error) {
	p := model.Project{Root: s.root, Database: s.path}
	err := s.db.QueryRowContext(ctx, "SELECT id, created_at FROM project WHERE singleton = 1").Scan(&p.ID, &p.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Project{}, fmt.Errorf("read project identity: %w", model.ErrNotFound)
	}
	if err != nil {
		return model.Project{}, fmt.Errorf("read project identity: %w", err)
	}
	return p, nil
}

func (s *Store) requireWritable() error {
	if !s.writable {
		return fmt.Errorf("database is read-only: %w", model.ErrInvalid)
	}
	return nil
}

func (s *Store) validateSchema(ctx context.Context) error {
	var version int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}
	if version >= 1 && version < schemaVersion && !s.writable {
		return fmt.Errorf("database uses schema %d; run mnemo migrate (a backup is written first): %w", version, model.ErrConflict)
	}
	if version != schemaVersion {
		return fmt.Errorf("unsupported database schema version %d: %w", version, model.ErrInvalid)
	}
	// Preparing explicit columns also detects missing or incompatible tables.
	for _, query := range []string{
		"SELECT singleton, id, created_at FROM project LIMIT 0",
		"SELECT " + sessionColumns + " FROM sessions s LIMIT 0",
		"SELECT " + eventColumns + " FROM events LIMIT 0",
		"SELECT harness, source_session_id, session_id FROM source_sessions LIMIT 0",
		"SELECT " + actionKeyedColumns + ", anchor, search_text FROM action_observations LIMIT 0",
		"SELECT rowid FROM action_search LIMIT 0",
		"SELECT name, sequence FROM spool_receipts LIMIT 0",
		"SELECT leaf_index, sequence, hash FROM merkle_leaves LIMIT 0",
		"SELECT position, hash FROM merkle_frontier LIMIT 0",
		"SELECT sequence, session_id, generation, fields, event_id, received_at, harness, source_session_id, source_timestamp, agent_id, parent_agent_id, turn_id, type FROM cost_observations LIMIT 0",
		"SELECT payload_sha256, pruned_at FROM events LIMIT 0",
		"SELECT sequence, detector, fingerprint FROM event_redactions LIMIT 0",
	} {
		rows, err := s.db.QueryContext(ctx, query)
		if err != nil {
			return fmt.Errorf("validate database schema: %w: %w", model.ErrInvalid, err)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("close schema inspection: %w", err)
		}
	}
	return nil
}

// Check performs only read operations, including on a writable Store.
func (s *Store) Check(ctx context.Context) error {
	if err := s.validateSchema(ctx); err != nil {
		return err
	}
	if _, err := s.Project(ctx); err != nil {
		return err
	}
	var journalMode string
	if err := s.db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journalMode); err != nil {
		return fmt.Errorf("inspect journal mode: %w", err)
	}
	if journalMode != "wal" && journalMode != "delete" {
		return fmt.Errorf("unexpected database journal mode: %w", model.ErrInvalid)
	}
	var identityIndex int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM pragma_index_list('events') WHERE name = 'events_source_identity' AND "unique" = 1 AND partial = 1`).Scan(&identityIndex); err != nil {
		return fmt.Errorf("inspect event identity index: %w", err)
	}
	if identityIndex != 1 {
		return fmt.Errorf("missing event identity constraint: %w", model.ErrInvalid)
	}
	var foreignKeys, synchronous int
	if err := s.db.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&foreignKeys); err != nil {
		return fmt.Errorf("inspect foreign key setting: %w", err)
	}
	if err := s.db.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&synchronous); err != nil {
		return fmt.Errorf("inspect durability setting: %w", err)
	}
	if foreignKeys != 1 || synchronous != 2 {
		return fmt.Errorf("unexpected database connection settings: %w", model.ErrInvalid)
	}
	rows, err := s.db.QueryContext(ctx, "PRAGMA integrity_check")
	if err != nil {
		return fmt.Errorf("check database integrity: %w", err)
	}
	for rows.Next() {
		var result string
		if err := rows.Scan(&result); err != nil {
			rows.Close()
			return fmt.Errorf("read integrity check: %w", err)
		}
		if result != "ok" {
			rows.Close()
			return fmt.Errorf("database integrity check failed: %w", model.ErrInvalid)
		}
	}
	err = rows.Err()
	closeErr := rows.Close()
	if err != nil {
		return fmt.Errorf("finish integrity check: %w", err)
	}
	if closeErr != nil {
		return fmt.Errorf("close integrity check: %w", closeErr)
	}
	rows, err = s.db.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return fmt.Errorf("check foreign keys: %w", err)
	}
	defer rows.Close()
	if rows.Next() {
		return fmt.Errorf("database foreign key check failed: %w", model.ErrInvalid)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("finish foreign key check: %w", err)
	}
	return nil
}

// Backup makes a consistent standalone database and never replaces a destination.
func (s *Store) Backup(ctx context.Context, destination string) error {
	if strings.TrimSpace(destination) == "" {
		return fmt.Errorf("backup destination: %w", model.ErrInvalid)
	}
	path, err := filepath.Abs(destination)
	if err != nil {
		return fmt.Errorf("resolve backup destination: %w", err)
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if errors.Is(err, os.ErrExist) {
		return fmt.Errorf("backup destination already exists: %w", model.ErrConflict)
	}
	if err != nil {
		return fmt.Errorf("create backup destination: %w", err)
	}
	complete := false
	defer func() {
		if !complete {
			os.Remove(path)
		}
	}()
	if err := file.Close(); err != nil {
		return fmt.Errorf("close backup destination: %w", err)
	}
	db, err := connect(ctx, s.path, false)
	if err != nil {
		return fmt.Errorf("open backup source: %w", err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, "VACUUM INTO ?", path); err != nil {
		return fmt.Errorf("create database snapshot: %w", err)
	}
	complete = true
	return nil
}

const schema = `
CREATE TABLE project (
 singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
 id TEXT NOT NULL UNIQUE,
 created_at TEXT NOT NULL
);
CREATE TABLE sessions (
 id TEXT PRIMARY KEY,
 harness TEXT NOT NULL,
 source_session_id TEXT NOT NULL,
 harness_version TEXT NOT NULL,
 adapter_version TEXT NOT NULL,
 working_directory TEXT NOT NULL,
 started_at TEXT NOT NULL,
 ended_at TEXT NOT NULL DEFAULT '',
 exit_code INTEGER
);
CREATE TABLE events (
 sequence INTEGER PRIMARY KEY AUTOINCREMENT,
 id TEXT NOT NULL UNIQUE,
 received_at TEXT NOT NULL,
 session_id TEXT NOT NULL REFERENCES sessions(id),
 harness TEXT NOT NULL,
 source_session_id TEXT NOT NULL,
 harness_version TEXT NOT NULL,
 adapter_version TEXT NOT NULL,
 type TEXT NOT NULL,
 source_event_id TEXT NOT NULL,
 source_timestamp TEXT NOT NULL,
 agent_id TEXT NOT NULL,
 parent_agent_id TEXT NOT NULL,
 turn_id TEXT NOT NULL,
 tool_call_id TEXT NOT NULL,
 tool_name TEXT NOT NULL,
 working_directory TEXT NOT NULL,
 payload BLOB NOT NULL
);
CREATE INDEX events_session_sequence ON events(session_id, sequence);
CREATE UNIQUE INDEX events_source_identity ON events(session_id, harness, source_session_id, agent_id, type, source_event_id) WHERE source_event_id != '';
CREATE INDEX sessions_started ON sessions(started_at DESC, id DESC);
CREATE TABLE source_sessions (
 harness TEXT NOT NULL,
 source_session_id TEXT NOT NULL,
 session_id TEXT NOT NULL REFERENCES sessions(id),
 PRIMARY KEY (harness, source_session_id)
);
`
