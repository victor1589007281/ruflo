package botstore

import (
	"context"
	_ "embed"
	"fmt"
)

//go:embed schema.sql
var schemaSQL string

type runColumnMigration struct {
	name string
	ddl  string
}

var runColumnMigrations = []runColumnMigration{
	{"cancel_reason", `ALTER TABLE runs ADD COLUMN cancel_reason TEXT NOT NULL DEFAULT ''`},
	{"cancel_source", `ALTER TABLE runs ADD COLUMN cancel_source TEXT NOT NULL DEFAULT ''`},
	{"budget_json", `ALTER TABLE runs ADD COLUMN budget_json TEXT NOT NULL DEFAULT ''`},
}

// migrate applies schema.sql inside a single transaction. Every statement uses
// IF NOT EXISTS so Open is idempotent and safe on an existing bot.db.
// 对于在加列前已存在的 runs 表，通过 PRAGMA table_info 检查后逐列幂等 ALTER TABLE ADD COLUMN。
func (s *Store) migrate(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("botstore: begin migration: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, schemaSQL); err != nil {
		return fmt.Errorf("botstore: apply schema: %w", err)
	}

	rows, err := tx.QueryContext(ctx, `PRAGMA table_info(runs)`)
	if err != nil {
		return fmt.Errorf("botstore: pragma table_info(runs): %w", err)
	}
	existing := map[string]bool{}
	for rows.Next() {
		var cid int
		var name, ctype string
		var notNull, pk int
		var dflt any
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &pk); err != nil {
			_ = rows.Close()
			return fmt.Errorf("botstore: scan table_info(runs): %w", err)
		}
		existing[name] = true
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("botstore: close table_info(runs): %w", err)
	}
	for _, col := range runColumnMigrations {
		if !existing[col.name] {
			if _, err := tx.ExecContext(ctx, col.ddl); err != nil {
				return fmt.Errorf("botstore: add runs.%s: %w", col.name, err)
			}
		}
	}

	if _, err := tx.ExecContext(ctx, "PRAGMA user_version = 1"); err != nil {
		return fmt.Errorf("botstore: set user_version: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("botstore: commit migration: %w", err)
	}
	return nil
}
