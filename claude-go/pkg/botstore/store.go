// Package botstore implements the SQLite persistence layer for Super Desk.
//
// Concurrency model:
//   - A single physical SQLite connection (SetMaxOpenConns(1)) in WAL mode.
//   - Every write transaction goes through MutateTx, which serializes writers
//     with s.mu and executes BEGIN IMMEDIATE on a dedicated *sql.Conn.
//   - All SQL inside a transaction runs on t.conn (never s.db), avoiding
//     self-deadlock on the single pooled connection.
//   - Public methods never call other public locking methods: they either run
//     read-only queries on s.db directly or delegate to unexported helpers that
//     accept a dbQuerier (*sql.DB / *sql.Conn / *sql.Tx).
package botstore

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

// Store is a concurrency-safe handle to a Super Desk bot.db database.
type Store struct {
	db   *sql.DB
	path string
	mu   sync.Mutex // serializes all write transactions (BEGIN IMMEDIATE ... COMMIT)
}

// Open opens (creating if necessary) a bot.db at path, enables WAL / busy_timeout /
// foreign_keys pragmas and runs idempotent schema migrations.
func Open(path string) (*Store, error) {
	if path == "" {
		return nil, fmt.Errorf("botstore: empty db path")
	}
	dsn := path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("botstore: open sqlite: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	s := &Store{db: db, path: path}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.migrate(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the underlying database handle.
func (s *Store) Close() error { return s.db.Close() }

// Path returns the filesystem path passed to Open.
func (s *Store) Path() string { return s.path }

// Tx is a write-transaction scope bound to one SQLite connection.
// It must only be used inside MutateTx.
type Tx struct {
	conn   *sql.Conn
	ctx    context.Context
	userID string
}

// MutateTx executes fn inside a BEGIN IMMEDIATE transaction on the single
// connection, serialized across all callers by s.mu. Any returned error or panic
// rolls the transaction back (panics are re-raised after rollback).
func (s *Store) MutateTx(ctx context.Context, userID string, fn func(tx *Tx) error) (err error) {
	if fn == nil {
		return fmt.Errorf("botstore: nil MutateTx callback")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()

	if _, err = conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}

	committed := false
	defer func() {
		if r := recover(); r != nil {
			rollbackConn(conn)
			panic(r)
		}
		if !committed {
			rollbackConn(conn)
		}
	}()

	tx := &Tx{conn: conn, ctx: ctx, userID: userID}
	if err := fn(tx); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return err
	}
	committed = true
	return nil
}

func rollbackConn(conn *sql.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _ = conn.ExecContext(ctx, "ROLLBACK")
}

// Event appends an event to event_log for the userID passed to MutateTx and
// returns the globally monotonic allocated seq.
func (t *Tx) Event(eventType, entityID string, payload any) (int64, error) {
	return t.event(t.userID, eventType, entityID, payload)
}

func (t *Tx) event(userID, eventType, entityID string, payload any) (int64, error) {
	return insertEventTx(t.ctx, t.conn, userID, eventType, entityID, payload)
}

// eventWithPayloadSeq inserts an event and then rewrites payload_json using
// makePayload(seq) so fields such as ChatMessage.Seq or Subject.UpdatedSeq inside
// the payload match the assigned event seq exactly.
func (t *Tx) eventWithPayloadSeq(userID, eventType, entityID string, makePayload func(seq int64) any) (int64, error) {
	seq, err := insertEventTx(t.ctx, t.conn, userID, eventType, entityID, map[string]any{})
	if err != nil {
		return 0, err
	}
	raw, err := marshalJSONBytes(makePayload(seq))
	if err != nil {
		return 0, err
	}
	if _, err := t.conn.ExecContext(t.ctx, `UPDATE event_log SET payload_json = ? WHERE seq = ?`, string(raw), seq); err != nil {
		return 0, err
	}
	return seq, nil
}
