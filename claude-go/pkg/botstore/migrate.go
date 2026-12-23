package botstore

import (
	"context"
	_ "embed"
	"fmt"
)

//go:embed schema.sql
var schemaSQL string

// migrate applies schema.sql inside a single transaction. Every statement uses
// IF NOT EXISTS so Open is idempotent and safe on an existing bot.db.
func (s *Store) migrate(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("botstore: begin migration: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, schemaSQL); err != nil {
		return fmt.Errorf("botstore: apply schema: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "PRAGMA user_version = 1"); err != nil {
		return fmt.Errorf("botstore: set user_version: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("botstore: commit migration: %w", err)
	}
	return nil
}
