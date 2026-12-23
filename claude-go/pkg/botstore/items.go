package botstore

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/anthropic/claude-go/pkg/botcontract"
)

const botItemCols = `id, user_id, kind, title, body, meta, subject_key, session_id, run_id, state, irreversible, tier, options_json, resolution_json, origin_chat_msg_id, snooze_until, dedupe_key, version, created_at, updated_at`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanBotItem(s rowScanner) (botcontract.BotItem, error) {
	var it botcontract.BotItem
	var irreversible int
	var optsJSON, resJSON string
	err := s.Scan(
		&it.ID, &it.UserID, &it.Kind, &it.Title, &it.Body, &it.Meta,
		&it.SubjectKey, &it.SessionID, &it.RunID, &it.State, &irreversible, &it.Tier,
		&optsJSON, &resJSON, &it.OriginChatMsgID, &it.SnoozeUntil, &it.DedupeKey,
		&it.Version, &it.CreatedAt, &it.UpdatedAt,
	)
	if err != nil {
		return botcontract.BotItem{}, err
	}
	it.Irreversible = irreversible != 0
	opts, err := parseOptions(optsJSON)
	if err != nil {
		return botcontract.BotItem{}, err
	}
	it.Options = opts
	res, err := parseResolution(resJSON)
	if err != nil {
		return botcontract.BotItem{}, err
	}
	it.Resolution = res
	return it, nil
}

func getItemTx(ctx context.Context, q dbQuerier, userID, id string) (*botcontract.BotItem, error) {
	row := q.QueryRowContext(ctx, `SELECT `+botItemCols+` FROM bot_items WHERE user_id = ? AND id = ?`, userID, id)
	it, err := scanBotItem(row)
	if err != nil {
		return nil, wrapNotFound(err)
	}
	return &it, nil
}

func findActiveByDedupeTx(ctx context.Context, q dbQuerier, userID, dedupeKey string) (*botcontract.BotItem, error) {
	row := q.QueryRowContext(ctx,
		`SELECT `+botItemCols+` FROM bot_items WHERE user_id = ? AND dedupe_key = ? AND state IN ('needs_you','snoozed') ORDER BY created_at ASC, rowid ASC LIMIT 1`,
		userID, dedupeKey)
	it, err := scanBotItem(row)
	if err != nil {
		return nil, wrapNotFound(err)
	}
	return &it, nil
}

func insertItemRowTx(ctx context.Context, q dbQuerier, it *botcontract.BotItem) error {
	_, err := q.ExecContext(ctx,
		`INSERT INTO bot_items (`+botItemCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		it.ID, it.UserID, it.Kind, it.Title, it.Body, it.Meta,
		it.SubjectKey, it.SessionID, it.RunID, it.State, boolToInt(it.Irreversible), it.Tier,
		optionsJSON(it.Options), resolutionJSON(it.Resolution), it.OriginChatMsgID, it.SnoozeUntil, it.DedupeKey,
		it.Version, it.CreatedAt, it.UpdatedAt,
	)
	return err
}

func updateItemMutableTx(ctx context.Context, q dbQuerier, it *botcontract.BotItem) error {
	_, err := q.ExecContext(ctx,
		`UPDATE bot_items SET kind=?, title=?, body=?, meta=?, subject_key=?, session_id=?, run_id=?, state=?, irreversible=?, tier=?, options_json=?, resolution_json=?, origin_chat_msg_id=?, snooze_until=?, dedupe_key=?, version=?, updated_at=? WHERE user_id=? AND id=?`,
		it.Kind, it.Title, it.Body, it.Meta, it.SubjectKey, it.SessionID, it.RunID, it.State,
		boolToInt(it.Irreversible), it.Tier, optionsJSON(it.Options), resolutionJSON(it.Resolution),
		it.OriginChatMsgID, it.SnoozeUntil, it.DedupeKey, it.Version, it.UpdatedAt, it.UserID, it.ID,
	)
	return err
}

func emitItemUpdatedTx(t *Tx, it *botcontract.BotItem) error {
	_, err := t.event(it.UserID, botcontract.EventItemUpdated, it.ID, it)
	return err
}

// CreateItem inserts a new item with version=1 and returns (item, true, nil).
// If dedupeKey is non-empty and an active (needs_you/snoozed) item with the same
// (user_id, dedupe_key) already exists, no row is created and that existing item
// is returned with created=false. Concurrent creators are serialized by the
// transaction and backed by the partial unique index ux_bot_items_active_dedupe.
func (s *Store) CreateItem(ctx context.Context, userID string, it *botcontract.BotItem) (*botcontract.BotItem, bool, error) {
	if it == nil {
		return nil, false, botcontract.ErrInvalidInput
	}
	var out *botcontract.BotItem
	created := false
	err := s.MutateTx(ctx, userID, func(t *Tx) error {
		v := *it
		v.UserID = userID
		if v.ID == "" {
			v.ID = newID("it")
		}
		if v.Kind == "" {
			v.Kind = "decision"
		}
		if v.State == "" {
			v.State = botcontract.ItemStateNeedsYou
		}
		v.Version = 1
		now := nowISO()
		if v.CreatedAt == "" {
			v.CreatedAt = now
		}
		v.UpdatedAt = now

		isActiveState := v.State == botcontract.ItemStateNeedsYou || v.State == botcontract.ItemStateSnoozed
		if v.DedupeKey != "" && isActiveState {
			ex, err := findActiveByDedupeTx(ctx, t.conn, userID, v.DedupeKey)
			if err == nil {
				out = ex
				created = false
				return nil
			}
			if err != botcontract.ErrNotFound {
				return err
			}
		}

		err := insertItemRowTx(ctx, t.conn, &v)
		if err != nil {
			if isUniqueViolation(err) && v.DedupeKey != "" {
				// Lost a race against the partial unique index (or another active row):
				// return the winning active row with created=false.
				if ex, lerr := findActiveByDedupeTx(ctx, t.conn, userID, v.DedupeKey); lerr == nil {
					out = ex
					created = false
					return nil
				}
			}
			return err
		}
		if err := emitItemUpdatedTx(t, &v); err != nil {
			return err
		}
		out = &v
		created = true
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	*it = *out
	return out, created, nil
}

// GetItem fetches one item by user and id (botcontract.ErrNotFound if absent).
func (s *Store) GetItem(ctx context.Context, userID, id string) (*botcontract.BotItem, error) {
	return getItemTx(ctx, s.db, userID, id)
}

// ListItems returns items for userID filtered by states (empty = all states),
// ordered by created_at ascending (then rowid for stable ties). Never returns nil slice.
func (s *Store) ListItems(ctx context.Context, userID string, states []string) ([]botcontract.BotItem, error) {
	return listItemsTx(ctx, s.db, userID, states)
}

func listItemsTx(ctx context.Context, q dbQuerier, userID string, states []string) ([]botcontract.BotItem, error) {
	query := `SELECT ` + botItemCols + ` FROM bot_items WHERE user_id = ?`
	args := []any{userID}
	if len(states) > 0 {
		cond, condArgs := inClause("state", states)
		query += ` AND ` + cond
		args = append(args, condArgs...)
	}
	query += ` ORDER BY created_at ASC, rowid ASC`
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []botcontract.BotItem{}
	for rows.Next() {
		it, err := scanBotItem(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// UpdateItemState transitions an item from needs_you|snoozed to resolved|superseded.
// When expectVersion > 0 it is checked before any idempotency shortcut so concurrent
// CAS writers with the same version produce exactly one winner and N-1 VersionConflictError.
// Re-applying the current state (when version matches or expectVersion == 0) returns the
// current item unchanged without bumping version.
func (s *Store) UpdateItemState(ctx context.Context, userID, id string, expectVersion int64, state string, res *botcontract.Resolution) (*botcontract.BotItem, error) {
	var out *botcontract.BotItem
	err := s.MutateTx(ctx, userID, func(t *Tx) error {
		cur, err := getItemTx(ctx, t.conn, userID, id)
		if err != nil {
			return err
		}
		if expectVersion > 0 && expectVersion != cur.Version {
			return &botcontract.VersionConflictError{CurrentVersion: cur.Version, Expected: expectVersion}
		}
		if cur.State == state {
			out = cur
			return nil
		}
		fromOK := cur.State == botcontract.ItemStateNeedsYou || cur.State == botcontract.ItemStateSnoozed
		toOK := state == botcontract.ItemStateResolved || state == botcontract.ItemStateSupersede
		if !fromOK || !toOK {
			return botcontract.ErrInvalidState
		}
		upd := *cur
		upd.State = state
		now := nowISO()
		if res != nil {
			rc := *res
			if rc.At == "" {
				rc.At = now
			}
			upd.Resolution = &rc
		}
		upd.SnoozeUntil = ""
		upd.Version = cur.Version + 1
		upd.UpdatedAt = now
		if err := updateItemMutableTx(ctx, t.conn, &upd); err != nil {
			return err
		}
		if err := emitItemUpdatedTx(t, &upd); err != nil {
			return err
		}
		out = &upd
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// SnoozeItem transitions needs_you or snoozed (re-snooze to a new time) to snoozed.
func (s *Store) SnoozeItem(ctx context.Context, userID, id string, expectVersion int64, until time.Time) (*botcontract.BotItem, error) {
	var out *botcontract.BotItem
	err := s.MutateTx(ctx, userID, func(t *Tx) error {
		cur, err := getItemTx(ctx, t.conn, userID, id)
		if err != nil {
			return err
		}
		if expectVersion > 0 && expectVersion != cur.Version {
			return &botcontract.VersionConflictError{CurrentVersion: cur.Version, Expected: expectVersion}
		}
		if cur.State != botcontract.ItemStateNeedsYou && cur.State != botcontract.ItemStateSnoozed {
			return botcontract.ErrInvalidState
		}
		upd := *cur
		now := nowISO()
		upd.State = botcontract.ItemStateSnoozed
		upd.SnoozeUntil = timeToISO(until)
		upd.Resolution = &botcontract.Resolution{Action: "snooze", Actor: "user", At: now}
		upd.Version = cur.Version + 1
		upd.UpdatedAt = now
		if err := updateItemMutableTx(ctx, t.conn, &upd); err != nil {
			return err
		}
		if err := emitItemUpdatedTx(t, &upd); err != nil {
			return err
		}
		out = &upd
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// UpsertItem inserts or updates an item inside the surrounding transaction.
// See contract §3: new rows get version=1; existing rows check expectVersion (when >0),
// overwrite mutable fields with version+1, and emit item.updated with the fresh row.
// On insert dedupe_key collision with an active row, that active row's
// title/body/meta/options (and non-empty tier/subject/session/run) are updated,
// version is bumped, and the winning row is written back into *it.
func (t *Tx) UpsertItem(it *botcontract.BotItem, expectVersion int64) error {
	if it == nil {
		return botcontract.ErrInvalidInput
	}
	ctx := t.ctx
	userID := it.UserID
	if userID == "" {
		userID = t.userID
	}
	it.UserID = userID
	if it.ID == "" {
		it.ID = newID("it")
	}

	cur, err := getItemTx(ctx, t.conn, userID, it.ID)
	if err != nil && err != botcontract.ErrNotFound {
		return err
	}
	if cur == nil {
		v := *it
		now := nowISO()
		if v.State == "" {
			v.State = botcontract.ItemStateNeedsYou
		}
		v.Version = 1
		if v.CreatedAt == "" {
			v.CreatedAt = now
		}
		v.UpdatedAt = now
		err := insertItemRowTx(ctx, t.conn, &v)
		if err != nil {
			if isUniqueViolation(err) && v.DedupeKey != "" {
				ex, lerr := findActiveByDedupeTx(ctx, t.conn, userID, v.DedupeKey)
				if lerr == nil {
					// Update the existing active item's display/payload fields, keep its state.
					upd := *ex
					upd.Title = v.Title
					upd.Body = v.Body
					upd.Meta = v.Meta
					upd.Options = v.Options
					if v.Tier != "" {
						upd.Tier = v.Tier
					}
					if v.Kind != "" {
						upd.Kind = v.Kind
					}
					if v.SubjectKey != "" {
						upd.SubjectKey = v.SubjectKey
					}
					if v.SessionID != "" {
						upd.SessionID = v.SessionID
					}
					if v.RunID != "" {
						upd.RunID = v.RunID
					}
					upd.Version = ex.Version + 1
					upd.UpdatedAt = now
					if err := updateItemMutableTx(ctx, t.conn, &upd); err != nil {
						return err
					}
					if err := emitItemUpdatedTx(t, &upd); err != nil {
						return err
					}
					*it = upd
					return nil
				}
			}
			return err
		}
		if err := emitItemUpdatedTx(t, &v); err != nil {
			return err
		}
		*it = v
		return nil
	}

	if expectVersion > 0 && expectVersion != cur.Version {
		return &botcontract.VersionConflictError{CurrentVersion: cur.Version, Expected: expectVersion}
	}
	upd := *it
	upd.ID = cur.ID
	upd.UserID = cur.UserID
	upd.CreatedAt = cur.CreatedAt
	if upd.State == "" {
		upd.State = cur.State
	}
	upd.Version = cur.Version + 1
	upd.UpdatedAt = nowISO()
	if err := updateItemMutableTx(ctx, t.conn, &upd); err != nil {
		return err
	}
	if err := emitItemUpdatedTx(t, &upd); err != nil {
		return err
	}
	*it = upd
	return nil
}

// AnswerQuestionForItem atomically answers all open questions attached to itemID,
// transitions the item to resolved (allowed from needs_you or snoozed), and writes
// item.updated in the same transaction. Returns the (first) answered question or nil
// when the item had no open questions. Answering an already resolved/superseded item
// is an idempotent no-op when expectVersion is 0 or matches the current version.
func (s *Store) AnswerQuestionForItem(ctx context.Context, userID, itemID, optionID, answerText string, expectVersion int64, actor string) (*botcontract.Question, *botcontract.BotItem, error) {
	var outQ *botcontract.Question
	var outItem *botcontract.BotItem
	err := s.MutateTx(ctx, userID, func(t *Tx) error {
		cur, err := getItemTx(ctx, t.conn, userID, itemID)
		if err != nil {
			return err
		}
		if expectVersion > 0 && expectVersion != cur.Version {
			return &botcontract.VersionConflictError{CurrentVersion: cur.Version, Expected: expectVersion}
		}

		openQs, err := listOpenQuestionsByItemTx(ctx, t.conn, userID, itemID)
		if err != nil {
			return err
		}
		now := nowISO()
		actorEff := actor
		if actorEff == "" {
			actorEff = "user"
		}

		// Locate option label for OptionText / fallback answer text.
		optionText := ""
		if optionID != "" {
			for _, opt := range cur.Options {
				if opt.ID == optionID {
					optionText = opt.Label
					break
				}
			}
			if optionText == "" {
				for _, oq := range openQs {
					for _, opt := range oq.Options {
						if opt.ID == optionID {
							optionText = opt.Label
							break
						}
					}
					if optionText != "" {
						break
					}
				}
			}
		}

		// Answer all open questions on the item.
		for i := range openQs {
			oq := &openQs[i]
			qAnsText := answerText
			if qAnsText == "" && optionText != "" {
				qAnsText = optionText
			}
			if _, err := t.conn.ExecContext(ctx,
				`UPDATE questions SET state=?, answer_option_id=?, answer_text=?, answered_at=? WHERE user_id=? AND id=?`,
				botcontract.QuestionStateAnswered, optionID, qAnsText, now, userID, oq.ID); err != nil {
				return err
			}
			oq.State = botcontract.QuestionStateAnswered
			oq.AnswerOptionID = optionID
			oq.AnswerText = qAnsText
			oq.AnsweredAt = now
			if i == 0 {
				qCopy := *oq
				outQ = &qCopy
			}
		}

		if cur.State == botcontract.ItemStateResolved || cur.State == botcontract.ItemStateSupersede {
			// Already resolved/superseded: idempotent no-op on the item itself.
			outItem = cur
			return nil
		}
		if cur.State != botcontract.ItemStateNeedsYou && cur.State != botcontract.ItemStateSnoozed {
			return botcontract.ErrInvalidState
		}

		action := "approve"
		if optionID != "" {
			action = "option"
		} else if answerText != "" {
			action = "answer"
		}
		upd := *cur
		upd.State = botcontract.ItemStateResolved
		upd.Resolution = &botcontract.Resolution{
			Action:     action,
			OptionID:   optionID,
			OptionText: optionText,
			Text:       answerText,
			Actor:      actorEff,
			At:         now,
		}
		upd.SnoozeUntil = ""
		upd.Version = cur.Version + 1
		upd.UpdatedAt = now
		if err := updateItemMutableTx(ctx, t.conn, &upd); err != nil {
			return err
		}
		if err := emitItemUpdatedTx(t, &upd); err != nil {
			return err
		}
		outItem = &upd
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return outQ, outItem, nil
}

const questionCols = `id, user_id, item_id, run_id, session_id, subject_key, question, options_json, allow_multiple, state, answer_text, answer_option_id, created_at, answered_at`

func scanQuestion(s rowScanner) (botcontract.Question, error) {
	var q botcontract.Question
	var optsJSON string
	var allowMultiple int
	err := s.Scan(&q.ID, &q.UserID, &q.ItemID, &q.RunID, &q.SessionID, &q.SubjectKey,
		&q.Question, &optsJSON, &allowMultiple, &q.State, &q.AnswerText, &q.AnswerOptionID, &q.CreatedAt, &q.AnsweredAt)
	if err != nil {
		return botcontract.Question{}, err
	}
	q.AllowMultiple = allowMultiple != 0
	opts, err := parseOptions(optsJSON)
	if err != nil {
		return botcontract.Question{}, err
	}
	q.Options = opts
	return q, nil
}

func listOpenQuestionsByItemTx(ctx context.Context, q dbQuerier, userID, itemID string) ([]botcontract.Question, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT `+questionCols+` FROM questions WHERE user_id = ? AND item_id = ? AND state = ? ORDER BY created_at ASC, rowid ASC`,
		userID, itemID, botcontract.QuestionStateOpen)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []botcontract.Question{}
	for rows.Next() {
		qq, err := scanQuestion(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, qq)
	}
	return out, rows.Err()
}

// CreateQuestion inserts a question row. If it references an existing item, an
// item.updated notification is emitted in the same transaction so SSE clients
// refresh question-derived state.
func (s *Store) CreateQuestion(ctx context.Context, userID string, q *botcontract.Question) error {
	if q == nil {
		return botcontract.ErrInvalidInput
	}
	return s.MutateTx(ctx, userID, func(t *Tx) error {
		if q.ID == "" {
			q.ID = newID("q")
		}
		q.UserID = userID
		if q.State == "" {
			q.State = botcontract.QuestionStateOpen
		}
		if q.CreatedAt == "" {
			q.CreatedAt = nowISO()
		}
		_, err := t.conn.ExecContext(ctx,
			`INSERT INTO questions (`+questionCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			q.ID, q.UserID, q.ItemID, q.RunID, q.SessionID, q.SubjectKey, q.Question,
			optionsJSON(q.Options), boolToInt(q.AllowMultiple), q.State, q.AnswerText, q.AnswerOptionID, q.CreatedAt, q.AnsweredAt)
		if err != nil {
			return err
		}
		if strings.TrimSpace(q.ItemID) != "" {
			if it, ierr := getItemTx(ctx, t.conn, userID, q.ItemID); ierr == nil && it != nil {
				if err := emitItemUpdatedTx(t, it); err != nil {
					return err
				}
			} else if ierr != nil && ierr != botcontract.ErrNotFound {
				return ierr
			}
		}
		return nil
	})
}

// OpenQuestionByRun returns the most recent open question for (userID, runID),
// or botcontract.ErrNotFound when none is open.
func (s *Store) OpenQuestionByRun(ctx context.Context, userID, runID string) (*botcontract.Question, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+questionCols+` FROM questions WHERE user_id = ? AND run_id = ? AND state = ? ORDER BY created_at DESC, rowid DESC LIMIT 1`,
		userID, runID, botcontract.QuestionStateOpen)
	q, err := scanQuestion(row)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, botcontract.ErrNotFound
		}
		return nil, err
	}
	return &q, nil
}
