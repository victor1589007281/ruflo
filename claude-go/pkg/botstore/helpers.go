package botstore

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/anthropic/claude-go/pkg/botcontract"
)

// dbQuerier is satisfied by *sql.DB, *sql.Conn and *sql.Tx.
type dbQuerier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func nowISO() string { return time.Now().UTC().Format(time.RFC3339Nano) }

func timeToISO(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func newID(prefix string) string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%s_%d", prefix, time.Now().UnixNano())
	}
	return prefix + "_" + hex.EncodeToString(b[:])
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "unique constraint failed")
}

func marshalJSONBytes(v any) ([]byte, error) { return json.Marshal(v) }

func mustJSONString(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(b)
}

func optionsJSON(opts []botcontract.Option) string {
	if len(opts) == 0 {
		return "[]"
	}
	b, err := json.Marshal(opts)
	if err != nil {
		return "[]"
	}
	return string(b)
}

func parseOptions(raw string) ([]botcontract.Option, error) {
	if strings.TrimSpace(raw) == "" || strings.TrimSpace(raw) == "null" {
		return nil, nil
	}
	var out []botcontract.Option
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, err
	}
	return out, nil
}

func resolutionJSON(res *botcontract.Resolution) string {
	if res == nil {
		return ""
	}
	return mustJSONString(res)
}

func parseResolution(raw string) (*botcontract.Resolution, error) {
	if strings.TrimSpace(raw) == "" || strings.TrimSpace(raw) == "null" {
		return nil, nil
	}
	var out botcontract.Resolution
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func resultCardJSON(rc *botcontract.ResultCard) string {
	if rc == nil {
		return ""
	}
	return mustJSONString(rc)
}

func parseResultCard(raw string) (*botcontract.ResultCard, error) {
	if strings.TrimSpace(raw) == "" || strings.TrimSpace(raw) == "null" {
		return nil, nil
	}
	var out botcontract.ResultCard
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// inClause builds "col IN (?, ?, ...)" for non-empty values. Callers must guard len(values) > 0.
func inClause(col string, values []string) (string, []any) {
	ph := make([]string, len(values))
	args := make([]any, len(values))
	for i, v := range values {
		ph[i] = "?"
		args[i] = v
	}
	return col + " IN (" + strings.Join(ph, ",") + ")", args
}

func insertEventTx(ctx context.Context, q dbQuerier, userID, eventType, entityID string, payload any) (int64, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return 0, fmt.Errorf("botstore: marshal event payload: %w", err)
	}
	res, err := q.ExecContext(ctx,
		`INSERT INTO event_log (user_id, type, entity_id, payload_json, created_at) VALUES (?, ?, ?, ?, ?)`,
		userID, eventType, entityID, string(raw), nowISO())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func parseEventPayload(raw string) map[string]any {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return map[string]any{}
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(trimmed), &m); err == nil && m != nil {
		return m
	}
	var v any
	if err := json.Unmarshal([]byte(trimmed), &v); err != nil {
		return map[string]any{"value": trimmed}
	}
	return map[string]any{"value": v}
}

func parseISOTime(s string) (time.Time, bool) {
	if s == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

// compareISO compares two RFC3339Nano strings by time value when parseable,
// falling back to lexicographic comparison.
func compareISO(a, b string) int {
	ta, oka := parseISOTime(a)
	tb, okb := parseISOTime(b)
	if oka && okb {
		if ta.Before(tb) {
			return -1
		}
		if ta.After(tb) {
			return 1
		}
		return 0
	}
	return strings.Compare(a, b)
}

func wrapNotFound(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return botcontract.ErrNotFound
	}
	return err
}
