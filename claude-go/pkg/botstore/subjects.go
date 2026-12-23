package botstore

import (
	"context"
	"database/sql"

	"github.com/anthropic/claude-go/pkg/botcontract"
)

const subjectCols = `user_id, key, kind, species, name, role, host, color, state, bubble, progress, steer, supplement, session_id, run_id, template_hash, updated_seq, created_at, updated_at`

func scanSubject(s rowScanner) (botcontract.Subject, string, error) {
	var sub botcontract.Subject
	var userID string
	var progress sql.NullFloat64
	var steer, supp int
	var createdAt string
	err := s.Scan(&userID, &sub.Key, &sub.Kind, &sub.Species, &sub.Name, &sub.Role, &sub.Host, &sub.Color,
		&sub.State, &sub.Bubble, &progress, &steer, &supp, &sub.SessionID, &sub.RunID,
		&sub.TemplateHash, &sub.UpdatedSeq, &createdAt, &sub.UpdatedAt)
	if err != nil {
		return botcontract.Subject{}, "", err
	}
	if progress.Valid {
		v := progress.Float64
		sub.Progress = &v
	}
	sub.Steer = steer != 0
	sub.Supplement = supp != 0
	return sub, createdAt, nil
}

func getSubjectTx(ctx context.Context, q dbQuerier, userID, key string) (*botcontract.Subject, string, error) {
	row := q.QueryRowContext(ctx, `SELECT `+subjectCols+` FROM subjects WHERE user_id = ? AND key = ?`, userID, key)
	sub, createdAt, err := scanSubject(row)
	if err != nil {
		return nil, "", wrapNotFound(err)
	}
	return &sub, createdAt, nil
}

func upsertSubjectRowTx(ctx context.Context, q dbQuerier, userID, createdAt string, sub *botcontract.Subject) error {
	_, err := q.ExecContext(ctx,
		`INSERT INTO subjects (`+subjectCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		 ON CONFLICT(user_id, key) DO UPDATE SET kind=excluded.kind, species=excluded.species, name=excluded.name,
		 role=excluded.role, host=excluded.host, color=excluded.color, state=excluded.state, bubble=excluded.bubble,
		 progress=excluded.progress, steer=excluded.steer, supplement=excluded.supplement, session_id=excluded.session_id,
		 run_id=excluded.run_id, template_hash=excluded.template_hash, updated_seq=excluded.updated_seq, updated_at=excluded.updated_at`,
		userID, sub.Key, sub.Kind, sub.Species, sub.Name, sub.Role, sub.Host, sub.Color,
		sub.State, sub.Bubble, sub.Progress, boolToInt(sub.Steer), boolToInt(sub.Supplement),
		sub.SessionID, sub.RunID, sub.TemplateHash, sub.UpdatedSeq, createdAt, sub.UpdatedAt)
	return err
}

// subjectDisplayEqual compares display/state projection fields (ignores UpdatedSeq,
// UpdatedAt and TemplateHash bookkeeping).
func subjectDisplayEqual(a, b botcontract.Subject) bool {
	if a.Kind != b.Kind || a.Species != b.Species || a.Name != b.Name || a.Role != b.Role ||
		a.Host != b.Host || a.Color != b.Color || a.State != b.State || a.Bubble != b.Bubble ||
		a.Steer != b.Steer || a.Supplement != b.Supplement || a.SessionID != b.SessionID || a.RunID != b.RunID {
		return false
	}
	if a.Progress == nil || b.Progress == nil {
		return a.Progress == nil && b.Progress == nil
	}
	return *a.Progress == *b.Progress
}

// UpsertSubjectSpec registers/updates a subject's identity spec. If a row already
// exists it preserves state/bubble/progress (and run_id unless session_id changes).
func (s *Store) UpsertSubjectSpec(ctx context.Context, userID string, sub botcontract.Subject) error {
	if sub.Key == "" {
		return botcontract.ErrInvalidInput
	}
	return s.MutateTx(ctx, userID, func(t *Tx) error {
		now := nowISO()
		cur, createdAt, err := getSubjectTx(ctx, t.conn, userID, sub.Key)
		if err != nil && err != botcontract.ErrNotFound {
			return err
		}
		if cur == nil {
			v := sub
			if v.State == "" {
				v.State = botcontract.SubjectIdle
			}
			v.UpdatedAt = now
			seq, err := t.eventWithPayloadSeq(userID, botcontract.EventSubjectUpdated, v.Key, func(seq int64) any {
				v.UpdatedSeq = seq
				return v
			})
			if err != nil {
				return err
			}
			v.UpdatedSeq = seq
			return upsertSubjectRowTx(ctx, t.conn, userID, now, &v)
		}

		merged := *cur
		if sub.Kind != "" {
			merged.Kind = sub.Kind
		}
		if sub.Species != "" {
			merged.Species = sub.Species
		}
		if sub.Name != "" {
			merged.Name = sub.Name
		}
		if sub.Role != "" {
			merged.Role = sub.Role
		}
		if sub.Host != "" {
			merged.Host = sub.Host
		}
		if sub.Color != "" {
			merged.Color = sub.Color
		}
		if sub.SessionID != "" {
			merged.SessionID = sub.SessionID
		}
		if sub.TemplateHash != "" {
			merged.TemplateHash = sub.TemplateHash
		}
		merged.Steer = sub.Steer
		merged.Supplement = sub.Supplement
		// Preserve runtime projection fields from existing row.
		merged.State = cur.State
		merged.Bubble = cur.Bubble
		merged.Progress = cur.Progress
		if sub.SessionID != "" && sub.SessionID != cur.SessionID {
			merged.RunID = sub.RunID
		} else {
			merged.RunID = cur.RunID
		}
		merged.UpdatedSeq = cur.UpdatedSeq

		if subjectDisplayEqual(*cur, merged) {
			merged.UpdatedAt = cur.UpdatedAt
			if merged.TemplateHash == cur.TemplateHash {
				return nil
			}
			// Only template hash changed: persist it without emitting an event or bumping updated_seq.
			return upsertSubjectRowTx(ctx, t.conn, userID, createdAt, &merged)
		}
		merged.UpdatedAt = now
		seq, err := t.eventWithPayloadSeq(userID, botcontract.EventSubjectUpdated, merged.Key, func(seq int64) any {
			merged.UpdatedSeq = seq
			return merged
		})
		if err != nil {
			return err
		}
		merged.UpdatedSeq = seq
		return upsertSubjectRowTx(ctx, t.conn, userID, createdAt, &merged)
	})
}

// UpsertSubjects writes projection subjects. Only subjects whose display/state
// fields actually changed (or that are newly inserted) get a subject.updated event
// and updated_seq = new event seq and a fresh updated_at; unchanged rows keep their
// previous updated_seq and updated_at untouched.
// Returns the current user's max event seq (or global latest seq when the user has none).
func (s *Store) UpsertSubjects(ctx context.Context, userID string, subs []botcontract.Subject) (int64, error) {
	var outSeq int64
	err := s.MutateTx(ctx, userID, func(t *Tx) error {
		maxSeq := int64(0)
		if err := t.conn.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq),0) FROM event_log WHERE user_id = ?`, userID).Scan(&maxSeq); err != nil {
			return err
		}
		now := nowISO()
		for i := range subs {
			sub := subs[i]
			if sub.Key == "" {
				continue
			}
			cur, createdAt, err := getSubjectTx(ctx, t.conn, userID, sub.Key)
			if err != nil && err != botcontract.ErrNotFound {
				return err
			}
			if cur == nil {
				v := sub
				if v.State == "" {
					v.State = botcontract.SubjectIdle
				}
				v.UpdatedAt = now
				seq, err := t.eventWithPayloadSeq(userID, botcontract.EventSubjectUpdated, v.Key, func(seq int64) any {
					v.UpdatedSeq = seq
					return v
				})
				if err != nil {
					return err
				}
				v.UpdatedSeq = seq
				if err := upsertSubjectRowTx(ctx, t.conn, userID, now, &v); err != nil {
					return err
				}
				subs[i].UpdatedSeq = seq
				subs[i].UpdatedAt = v.UpdatedAt
				if seq > maxSeq {
					maxSeq = seq
				}
				continue
			}

			if subjectDisplayEqual(*cur, sub) {
				// Unchanged display fields: keep updated_seq and updated_at untouched.
				if sub.TemplateHash != cur.TemplateHash {
					if _, err := t.conn.ExecContext(ctx,
						`UPDATE subjects SET template_hash = ? WHERE user_id = ? AND key = ?`,
						sub.TemplateHash, userID, sub.Key); err != nil {
						return err
					}
				}
				subs[i].UpdatedSeq = cur.UpdatedSeq
				subs[i].UpdatedAt = cur.UpdatedAt
				continue
			}

			v := sub
			v.UpdatedAt = now
			seq, err := t.eventWithPayloadSeq(userID, botcontract.EventSubjectUpdated, v.Key, func(seq int64) any {
				v.UpdatedSeq = seq
				return v
			})
			if err != nil {
				return err
			}
			v.UpdatedSeq = seq
			if err := upsertSubjectRowTx(ctx, t.conn, userID, createdAt, &v); err != nil {
				return err
			}
			subs[i].UpdatedSeq = seq
			subs[i].UpdatedAt = v.UpdatedAt
			if seq > maxSeq {
				maxSeq = seq
			}
		}
		if maxSeq == 0 {
			if err := t.conn.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq),0) FROM event_log`).Scan(&maxSeq); err != nil {
				return err
			}
		}
		outSeq = maxSeq
		return nil
	})
	if err != nil {
		return 0, err
	}
	return outSeq, nil
}

// ListSubjects returns all subjects for userID sorted by key ascending.
func (s *Store) ListSubjects(ctx context.Context, userID string) ([]botcontract.Subject, error) {
	return listSubjectsTx(ctx, s.db, userID)
}

// DeleteSubjects deletes rows matching user_id = ? AND key = ? for the given keys,
// along with those subjects' terminal runs (completed/failed/cancelled/interrupted)
// and their run_inputs (runs have no FK cascade). Non-terminal runs are left to the
// runtime's cancel path and never deleted here. It never touches other users' rows.
// An empty (or all-blank) keys slice is a no-op returning nil. When at least one
// subject or orphan terminal run is actually removed, a single bot.resync event is
// appended in the same transaction for userID so connected SSE clients trigger
// refreshBootstrap and drop the deleted rows immediately (the contract has no
// subject.deleted event type).
func (s *Store) DeleteSubjects(ctx context.Context, userID string, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	clean := make([]string, 0, len(keys))
	seen := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		if k == "" {
			continue
		}
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		clean = append(clean, k)
	}
	if len(clean) == 0 {
		return nil
	}
	return s.MutateTx(ctx, userID, func(t *Tx) error {
		deleted := make([]string, 0, len(clean))
		var runsDeleted int64
		for _, k := range clean {
			changed := false
			res, err := t.conn.ExecContext(ctx, `DELETE FROM subjects WHERE user_id = ? AND key = ?`, userID, k)
			if err != nil {
				return err
			}
			if n, err := res.RowsAffected(); err == nil && n > 0 {
				changed = true
			}
			// 清理终态 run 的 run_inputs（先子表后父表），再删终态 run 本身；
			// 即使 subject 行此前已被删掉（历史孤儿 run），同一入口也能收敛清干净。
			subQ := `SELECT id FROM runs WHERE user_id = ? AND subject_key = ? AND state IN ('completed','failed','cancelled','interrupted')`
			if _, err := t.conn.ExecContext(ctx, `DELETE FROM run_inputs WHERE user_id = ? AND run_id IN (`+subQ+`)`, userID, userID, k); err != nil {
				return err
			}
			rres, err := t.conn.ExecContext(ctx, `DELETE FROM runs WHERE user_id = ? AND subject_key = ? AND state IN ('completed','failed','cancelled','interrupted')`, userID, k)
			if err != nil {
				return err
			}
			if rn, err := rres.RowsAffected(); err == nil && rn > 0 {
				changed = true
				runsDeleted += rn
			}
			if changed {
				deleted = append(deleted, k)
			}
		}
		if len(deleted) == 0 {
			return nil
		}
		_, err := t.Event(botcontract.EventResync, "subjects", map[string]any{
			"reason":       "subjects_deleted",
			"keys":         deleted,
			"runs_deleted": runsDeleted,
		})
		return err
	})
}

func listSubjectsTx(ctx context.Context, q dbQuerier, userID string) ([]botcontract.Subject, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+subjectCols+` FROM subjects WHERE user_id = ? ORDER BY key ASC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []botcontract.Subject{}
	for rows.Next() {
		sub, _, err := scanSubject(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sub)
	}
	return out, rows.Err()
}
