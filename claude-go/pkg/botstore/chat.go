package botstore

import (
	"context"
	"encoding/json"

	"github.com/anthropic/claude-go/pkg/botcontract"
)

const chatCols = `id, user_id, role, kind, data_json, created_at, seq`

func scanChatRow(s rowScanner) (botcontract.ChatMessage, string, int64, error) {
	var id, userID, role, kind, dataJSON, createdAt string
	var seq int64
	if err := s.Scan(&id, &userID, &role, &kind, &dataJSON, &createdAt, &seq); err != nil {
		return botcontract.ChatMessage{}, "", 0, err
	}
	var m botcontract.ChatMessage
	if err := json.Unmarshal([]byte(dataJSON), &m); err != nil {
		return botcontract.ChatMessage{}, "", 0, err
	}
	// Authoritative scalar fields come from columns.
	m.ID = id
	m.UserID = userID
	m.Role = role
	m.Kind = kind
	m.CreatedAt = createdAt
	m.Seq = seq
	m.Items = nil
	return m, dataJSON, seq, nil
}

func getChatTx(ctx context.Context, q dbQuerier, userID, id string) (*botcontract.ChatMessage, error) {
	row := q.QueryRowContext(ctx, `SELECT `+chatCols+` FROM chat_messages WHERE user_id = ? AND id = ?`, userID, id)
	m, _, _, err := scanChatRow(row)
	if err != nil {
		return nil, wrapNotFound(err)
	}
	if err := hydrateChatItemsTx(ctx, q, userID, []*botcontract.ChatMessage{&m}); err != nil {
		return nil, err
	}
	return &m, nil
}

func hydrateChatItemsTx(ctx context.Context, q dbQuerier, userID string, msgs []*botcontract.ChatMessage) error {
	seen := map[string]struct{}{}
	ids := []string{}
	for _, m := range msgs {
		m.Items = nil
		for _, id := range m.ItemIDs {
			if id == "" {
				continue
			}
			if _, ok := seen[id]; !ok {
				seen[id] = struct{}{}
				ids = append(ids, id)
			}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	cond, condArgs := inClause("id", ids)
	args := append([]any{userID}, condArgs...)
	rows, err := q.QueryContext(ctx, `SELECT `+botItemCols+` FROM bot_items WHERE user_id = ? AND `+cond, args...)
	if err != nil {
		return err
	}
	byID := make(map[string]botcontract.BotItem, len(ids))
	for rows.Next() {
		it, err := scanBotItem(rows)
		if err != nil {
			rows.Close()
			return err
		}
		byID[it.ID] = it
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	for _, m := range msgs {
		var items []botcontract.BotItem
		for _, id := range m.ItemIDs {
			if it, ok := byID[id]; ok {
				items = append(items, it)
			}
		}
		m.Items = items // nil when none found; otherwise ordered by ItemIDs
	}
	return nil
}

func insertChatTx(t *Tx, userID string, m *botcontract.ChatMessage) error {
	if m == nil {
		return botcontract.ErrInvalidInput
	}
	ctx := t.ctx
	if userID == "" {
		userID = t.userID
	}
	if userID == "" {
		userID = m.UserID
	}
	if m.ID == "" {
		m.ID = newID("m")
	} else {
		// Idempotent insert on caller-supplied MessageID: return existing message as-is.
		existing, err := getChatTx(ctx, t.conn, userID, m.ID)
		if err != nil && err != botcontract.ErrNotFound {
			return err
		}
		if existing != nil {
			*m = *existing
			return nil
		}
	}
	m.UserID = userID
	if m.CreatedAt == "" {
		m.CreatedAt = nowISO()
	}
	if len(m.ItemIDs) == 0 && len(m.Items) > 0 {
		for _, it := range m.Items {
			if it.ID != "" {
				m.ItemIDs = append(m.ItemIDs, it.ID)
			}
		}
	}
	// Hydrate Items for SSE payload and return value (never persisted in data_json).
	if len(m.ItemIDs) > 0 {
		if err := hydrateChatItemsTx(ctx, t.conn, userID, []*botcontract.ChatMessage{m}); err != nil {
			return err
		}
	}

	seq, err := t.eventWithPayloadSeq(userID, botcontract.EventChatAppended, m.ID, func(seq int64) any {
		m.Seq = seq
		return m
	})
	if err != nil {
		return err
	}
	m.Seq = seq

	// Persist everything except Items.
	stored := *m
	stored.Items = nil
	raw, err := marshalJSONBytes(stored)
	if err != nil {
		return err
	}
	_, err = t.conn.ExecContext(ctx,
		`INSERT INTO chat_messages (`+chatCols+`) VALUES (?,?,?,?,?,?,?)`,
		m.ID, m.UserID, m.Role, m.Kind, string(raw), m.CreatedAt, m.Seq)
	return err
}

// InsertChat writes chat_messages (data_json without Items) and a chat.appended
// event inside the surrounding transaction. The event_log seq is written into
// both chat_messages.seq and m.Seq. Mutates *m to expose ID/Seq/CreatedAt/Items.
func (t *Tx) InsertChat(m *botcontract.ChatMessage) error {
	return insertChatTx(t, m.UserID, m)
}

// AppendChat persists a chat message with auto-generated ID ("m_...") when empty,
// CreatedAt and Seq (= event_log seq), emitting chat.appended in the same tx.
func (s *Store) AppendChat(ctx context.Context, userID string, m *botcontract.ChatMessage) (*botcontract.ChatMessage, error) {
	if m == nil {
		return nil, botcontract.ErrInvalidInput
	}
	err := s.MutateTx(ctx, userID, func(t *Tx) error {
		return insertChatTx(t, userID, m)
	})
	if err != nil {
		return nil, err
	}
	out := *m
	return &out, nil
}

// ListChat returns up to limit most recent chat messages for userID (limit<=0 -> 50),
// with seq < beforeSeq when beforeSeq > 0, sorted by seq ascending. Each message's
// Items are hydrated live from bot_items by ItemIDs (missing ids skipped).
func (s *Store) ListChat(ctx context.Context, userID string, limit int, beforeSeq int64) ([]botcontract.ChatMessage, error) {
	msgs, err := listChatTx(ctx, s.db, userID, limit, beforeSeq)
	if err != nil {
		return nil, err
	}
	out := make([]botcontract.ChatMessage, len(msgs))
	for i, m := range msgs {
		out[i] = *m
	}
	return out, nil
}

func listChatTx(ctx context.Context, q dbQuerier, userID string, limit int, beforeSeq int64) ([]*botcontract.ChatMessage, error) {
	if limit <= 0 {
		limit = 50
	}
	query := `SELECT ` + chatCols + ` FROM chat_messages WHERE user_id = ?`
	args := []any{userID}
	if beforeSeq > 0 {
		query += ` AND seq < ?`
		args = append(args, beforeSeq)
	}
	query += ` ORDER BY seq DESC LIMIT ?`
	args = append(args, limit)

	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	desc := []*botcontract.ChatMessage{}
	for rows.Next() {
		m, _, _, err := scanChatRow(rows)
		if err != nil {
			return nil, err
		}
		mCopy := m
		desc = append(desc, &mCopy)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Reverse to ascending seq order.
	asc := make([]*botcontract.ChatMessage, len(desc))
	for i := range desc {
		asc[i] = desc[len(desc)-1-i]
	}
	if err := hydrateChatItemsTx(ctx, q, userID, asc); err != nil {
		return nil, err
	}
	return asc, nil
}

// GetChat fetches a single chat message by id with Items hydrated (ErrNotFound if absent).
func (s *Store) GetChat(ctx context.Context, userID, id string) (*botcontract.ChatMessage, error) {
	return getChatTx(ctx, s.db, userID, id)
}
