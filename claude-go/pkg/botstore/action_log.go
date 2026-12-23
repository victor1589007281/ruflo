package botstore

import (
	"context"
	"encoding/json"
	"time"

	"github.com/anthropic/claude-go/pkg/botcontract"
)

// FindActionResult returns the stored ActionResponse for (userID, actionID),
// or botcontract.ErrNotFound when no receipt has been saved.
func (s *Store) FindActionResult(ctx context.Context, userID, actionID string) (*botcontract.ActionResponse, error) {
	var raw string
	err := s.db.QueryRowContext(ctx,
		`SELECT response_json FROM receipts WHERE user_id = ? AND action_id = ?`, userID, actionID).Scan(&raw)
	if err != nil {
		return nil, wrapNotFound(err)
	}
	var out botcontract.ActionResponse
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// SaveActionResult stores an action receipt idempotently (INSERT OR IGNORE on
// UNIQUE(user_id, action_id)): an existing receipt is never overwritten.
func (s *Store) SaveActionResult(ctx context.Context, userID, actionID, kind string, res *botcontract.ActionResponse) error {
	if res == nil {
		return botcontract.ErrInvalidInput
	}
	raw, err := json.Marshal(res)
	if err != nil {
		return err
	}
	return s.MutateTx(ctx, userID, func(t *Tx) error {
		_, err := t.conn.ExecContext(ctx,
			`INSERT OR IGNORE INTO receipts (id, user_id, action_id, kind, response_json, created_at) VALUES (?,?,?,?,?,?)`,
			newID("rc"), userID, actionID, kind, string(raw), nowISO())
		return err
	})
}

// CreateConfirmToken stores the sha256 hex of tokenPlain (never the plaintext).
func (s *Store) CreateConfirmToken(ctx context.Context, userID, tokenPlain, actionHash, summary string, expiresAt time.Time) error {
	if tokenPlain == "" {
		return botcontract.ErrInvalidInput
	}
	tokenHash := sha256Hex(tokenPlain)
	expStr := timeToISO(expiresAt)
	return s.MutateTx(ctx, userID, func(t *Tx) error {
		_, err := t.conn.ExecContext(ctx,
			`INSERT INTO confirm_tokens (token_hash, user_id, action_hash, summary, expires_at, used_at, created_at) VALUES (?,?,?,?,?,'',?)`,
			tokenHash, userID, actionHash, summary, expStr, nowISO())
		return err
	})
}

// ConsumeConfirmToken atomically marks a confirm token used iff it exists for
// (userID, actionHash), has never been used, and expires_at > now. Any failure
// (including cross-user reuse, wrong actionHash, expiry, or replay) returns
// botcontract.ErrConfirmTokenInvalid and leaves the row unconsumed.
func (s *Store) ConsumeConfirmToken(ctx context.Context, userID, tokenPlain, actionHash string) error {
	tokenHash := sha256Hex(tokenPlain)
	return s.MutateTx(ctx, userID, func(t *Tx) error {
		now := nowISO()
		res, err := t.conn.ExecContext(ctx,
			`UPDATE confirm_tokens SET used_at=? WHERE token_hash=? AND user_id=? AND action_hash=? AND used_at='' AND expires_at > ?`,
			now, tokenHash, userID, actionHash, now)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return botcontract.ErrConfirmTokenInvalid
		}
		return nil
	})
}
