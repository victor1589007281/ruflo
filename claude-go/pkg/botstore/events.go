package botstore

import (
	"context"
	"time"

	"github.com/anthropic/claude-go/pkg/botcontract"
)

// EventsAfter returns events for userID with seq > afterSeq ordered by seq ASC.
// limit <= 0 defaults to 200. payload_json is unmarshaled into Event.Payload
// (non-object payloads are wrapped as {"value": raw}).
func (s *Store) EventsAfter(ctx context.Context, userID string, afterSeq int64, limit int) ([]botcontract.Event, error) {
	if limit <= 0 {
		limit = 200
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT seq, user_id, type, entity_id, payload_json, created_at FROM event_log WHERE user_id = ? AND seq > ? ORDER BY seq ASC LIMIT ?`,
		userID, afterSeq, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []botcontract.Event{}
	for rows.Next() {
		var ev botcontract.Event
		var raw string
		if err := rows.Scan(&ev.Seq, &ev.UserID, &ev.Type, &ev.EntityID, &raw, &ev.CreatedAt); err != nil {
			return nil, err
		}
		ev.Payload = parseEventPayload(raw)
		out = append(out, ev)
	}
	return out, rows.Err()
}

// LatestSeq returns the global max(seq) of event_log (across all users), 0 if empty.
// Global monotonicity is required for SSE cursor progression.
func (s *Store) LatestSeq(ctx context.Context, userID string) (int64, error) {
	var maxSeq int64
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM event_log`).Scan(&maxSeq)
	return maxSeq, err
}

// MinSeq returns the global min(seq) of event_log, or 0 when event_log is empty.
func (s *Store) MinSeq(ctx context.Context) (int64, error) {
	var minSeq int64
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MIN(seq), 0) FROM event_log`).Scan(&minSeq)
	return minSeq, err
}

// Bootstrap reads a consistent snapshot inside one read transaction (serialized
// against writers via s.mu) and returns it with lastSeq = global max(event_log.seq).
// It is the fixed default (50 messages) contract entry point.
func (s *Store) Bootstrap(ctx context.Context, userID string) (*botcontract.BootstrapData, int64, error) {
	return s.BootstrapWithLimit(ctx, userID, 50)
}

// BootstrapWithLimit is Bootstrap with a caller-chosen latest-message page size.
// limit<=0 defaults to 50 and is clamped to <=200. MessagesHasMore reports whether
// older chat rows exist before the returned page.
func (s *Store) BootstrapWithLimit(ctx context.Context, userID string, limit int) (*botcontract.BootstrapData, int64, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = conn.Close() }()

	if _, err := conn.ExecContext(ctx, "BEGIN"); err != nil {
		return nil, 0, err
	}
	committed := false
	defer func() {
		if !committed {
			rctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, _ = conn.ExecContext(rctx, "ROLLBACK")
		}
	}()

	data := &botcontract.BootstrapData{
		ServerTime: nowISO(),
		Subjects:   []botcontract.Subject{},
		Items:      []botcontract.BotItem{},
		Runs:       []botcontract.Run{},
		Wakeups:    []botcontract.Wakeup{},
		Messages:   []botcontract.ChatMessage{},
	}
	var lastSeq int64
	if err := conn.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq),0) FROM event_log`).Scan(&lastSeq); err != nil {
		return nil, 0, err
	}

	subs, err := listSubjectsTx(ctx, conn, userID)
	if err != nil {
		return nil, 0, err
	}
	data.Subjects = subs

	// Items: all active (needs_you, snoozed) + recent 30 resolved/superseded.
	activeItems, err := listItemsTx(ctx, conn, userID, []string{botcontract.ItemStateNeedsYou, botcontract.ItemStateSnoozed})
	if err != nil {
		return nil, 0, err
	}
	closedRows, err := conn.QueryContext(ctx,
		`SELECT `+botItemCols+` FROM bot_items WHERE user_id = ? AND state IN ('resolved','superseded') ORDER BY updated_at DESC, created_at DESC, rowid DESC LIMIT 30`,
		userID)
	if err != nil {
		return nil, 0, err
	}
	items := make([]botcontract.BotItem, 0, len(activeItems)+30)
	seenItem := map[string]bool{}
	for _, it := range activeItems {
		if !seenItem[it.ID] {
			seenItem[it.ID] = true
			items = append(items, it)
		}
	}
	for closedRows.Next() {
		it, err := scanBotItem(closedRows)
		if err != nil {
			closedRows.Close()
			return nil, 0, err
		}
		if !seenItem[it.ID] {
			seenItem[it.ID] = true
			items = append(items, it)
		}
	}
	if err := closedRows.Err(); err != nil {
		closedRows.Close()
		return nil, 0, err
	}
	closedRows.Close()
	data.Items = items

	// Runs: active (queued/running) + most recent 50 runs, deduplicated.
	activeRuns, err := queryRuns(ctx, conn,
		`SELECT `+runCols+` FROM runs WHERE user_id = ? AND state IN ('queued','running') ORDER BY created_at ASC, rowid ASC`, userID)
	if err != nil {
		return nil, 0, err
	}
	recentRuns, err := queryRuns(ctx, conn,
		`SELECT `+runCols+` FROM runs WHERE user_id = ? ORDER BY created_at DESC, rowid DESC LIMIT 50`, userID)
	if err != nil {
		return nil, 0, err
	}
	runs := make([]botcontract.Run, 0, len(activeRuns)+len(recentRuns))
	seenRun := map[string]bool{}
	for _, r := range activeRuns {
		if !seenRun[r.ID] {
			seenRun[r.ID] = true
			runs = append(runs, r)
		}
	}
	for _, r := range recentRuns {
		if !seenRun[r.ID] {
			seenRun[r.ID] = true
			runs = append(runs, r)
		}
	}
	data.Runs = runs

	// Layout (default doc + version 0 when unsaved).
	layoutDoc, layoutVer, err := getLayoutRowTx(ctx, conn, userID)
	if err != nil && err != botcontract.ErrNotFound {
		return nil, 0, err
	}
	if layoutDoc == nil {
		data.Layout = *defaultDoc()
		data.LayoutVersion = 0
	} else {
		data.Layout = *layoutDoc
		data.LayoutVersion = layoutVer
	}

	focus, err := getFocusTx(ctx, conn, userID)
	if err != nil {
		return nil, 0, err
	}
	data.Focus = focus

	wakeups, err := listWakeupsTx(ctx, conn, userID, time.Time{}, time.Time{})
	if err != nil {
		return nil, 0, err
	}
	data.Wakeups = wakeups

	chatMsgs, err := listChatTx(ctx, conn, userID, limit+1, 0)
	if err != nil {
		return nil, 0, err
	}
	hasMore := len(chatMsgs) > limit
	if hasMore {
		// listChatTx returns ascending seq: drop the oldest probe row.
		chatMsgs = chatMsgs[len(chatMsgs)-limit:]
	}
	msgs := make([]botcontract.ChatMessage, len(chatMsgs))
	for i, m := range chatMsgs {
		msgs[i] = *m
	}
	data.Messages = msgs
	data.MessagesHasMore = hasMore

	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return nil, 0, err
	}
	committed = true
	return data, lastSeq, nil
}
