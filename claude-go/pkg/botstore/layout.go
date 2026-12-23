package botstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/anthropic/claude-go/pkg/botcontract"
)

// DefaultLayoutDoc returns a fresh default desktop layout with 4 widgets:
// review, kanban, memo, pomodoro (positions per contract §3).
func DefaultLayoutDoc() *botcontract.LayoutDoc {
	return defaultDoc()
}

func defaultDoc() *botcontract.LayoutDoc {
	now := nowISO()
	return &botcontract.LayoutDoc{
		Profile: "desktop",
		Widgets: []botcontract.LayoutWidget{
			{ID: "w_review_1", Type: "review", X: 0, Y: 0, W: 360, H: 300, Collapsed: false, UpdatedAt: now},
			{ID: "w_kanban_1", Type: "kanban", X: 380, Y: 0, W: 640, H: 300, Collapsed: false, UpdatedAt: now},
			{ID: "w_memo_1", Type: "memo", X: 0, Y: 320, W: 280, H: 200, Collapsed: false, UpdatedAt: now},
			{ID: "w_pomodoro_1", Type: "pomodoro", X: 300, Y: 320, W: 260, H: 200, Collapsed: false, UpdatedAt: now},
		},
	}
}

func cloneLayoutDoc(doc *botcontract.LayoutDoc) botcontract.LayoutDoc {
	out := botcontract.LayoutDoc{
		Profile:        doc.Profile,
		Widgets:        make([]botcontract.LayoutWidget, len(doc.Widgets)),
		CollapsedOrder: append([]string(nil), doc.CollapsedOrder...),
	}
	for i, w := range doc.Widgets {
		wc := w
		if w.Props != nil {
			wc.Props = make(map[string]any, len(w.Props))
			for k, v := range w.Props {
				wc.Props[k] = v
			}
		}
		out.Widgets[i] = wc
	}
	return out
}

func normalizeLayoutDoc(doc *botcontract.LayoutDoc, now string) botcontract.LayoutDoc {
	d := cloneLayoutDoc(doc)
	if d.Profile == "" {
		d.Profile = "desktop"
	}
	for i := range d.Widgets {
		if d.Widgets[i].UpdatedAt == "" {
			d.Widgets[i].UpdatedAt = now
		}
	}
	return d
}

func getLayoutRowTx(ctx context.Context, q dbQuerier, userID string) (*botcontract.LayoutDoc, int64, error) {
	var docJSON string
	var ver int64
	err := q.QueryRowContext(ctx, `SELECT doc_json, version FROM desk_layouts WHERE user_id = ?`, userID).Scan(&docJSON, &ver)
	if err != nil {
		return nil, 0, wrapNotFound(err)
	}
	var d botcontract.LayoutDoc
	if err := json.Unmarshal([]byte(docJSON), &d); err != nil {
		return nil, 0, err
	}
	if d.Widgets == nil {
		d.Widgets = []botcontract.LayoutWidget{}
	}
	return &d, ver, nil
}

func getLayoutRevTx(ctx context.Context, q dbQuerier, userID string, version int64) (*botcontract.LayoutDoc, bool, error) {
	var docJSON string
	err := q.QueryRowContext(ctx, `SELECT doc_json FROM desk_layout_revs WHERE user_id = ? AND version = ?`, userID, version).Scan(&docJSON)
	if err != nil {
		return nil, false, nil
	}
	var d botcontract.LayoutDoc
	if err := json.Unmarshal([]byte(docJSON), &d); err != nil {
		return nil, false, err
	}
	return &d, true, nil
}

func writeLayoutTx(ctx context.Context, q dbQuerier, userID string, version int64, doc *botcontract.LayoutDoc, now string) error {
	raw, err := marshalJSONBytes(doc)
	if err != nil {
		return err
	}
	if _, err := q.ExecContext(ctx,
		`INSERT INTO desk_layouts (user_id, version, doc_json, updated_at) VALUES (?,?,?,?)
		 ON CONFLICT(user_id) DO UPDATE SET version=excluded.version, doc_json=excluded.doc_json, updated_at=excluded.updated_at`,
		userID, version, string(raw), now); err != nil {
		return err
	}
	if _, err := q.ExecContext(ctx,
		`INSERT INTO desk_layout_revs (user_id, version, doc_json, created_at) VALUES (?,?,?,?)`,
		userID, version, string(raw), now); err != nil {
		return err
	}
	// Keep bounded revision history for three-way merge base lookups.
	_, _ = q.ExecContext(ctx,
		`DELETE FROM desk_layout_revs WHERE user_id = ? AND version < ?`,
		userID, version-64)
	return nil
}

// GetLayout returns the saved layout and version, or (defaultDoc, 0, nil) when no
// layout has been saved yet so a first SaveLayout with baseVersion 0 (or 1) creates v1.
func (s *Store) GetLayout(ctx context.Context, userID string) (*botcontract.LayoutDoc, int64, error) {
	d, ver, err := getLayoutRowTx(ctx, s.db, userID)
	if err == botcontract.ErrNotFound {
		return defaultDoc(), 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	return d, ver, nil
}

// SaveLayout persists layout doc with optimistic versioning and widget-level 3-way merge.
// See contract §3 for the exact rules. Returns (newVersion, savedDoc, merged, err).
func (s *Store) SaveLayout(ctx context.Context, userID string, baseVersion int64, doc *botcontract.LayoutDoc) (int64, *botcontract.LayoutDoc, bool, error) {
	if doc == nil {
		return 0, nil, false, botcontract.ErrInvalidInput
	}
	var outVer int64
	var outDoc *botcontract.LayoutDoc
	var outMerged bool

	err := s.MutateTx(ctx, userID, func(t *Tx) error {
		now := nowISO()
		curDoc, curVersion, err := getLayoutRowTx(ctx, t.conn, userID)
		if err != nil && err != botcontract.ErrNotFound {
			return err
		}

		if curDoc == nil {
			// No persisted row yet.
			if baseVersion != 0 && baseVersion != 1 {
				return &botcontract.VersionConflictError{CurrentVersion: 1, Expected: baseVersion}
			}
			d := normalizeLayoutDoc(doc, now)
			if err := writeLayoutTx(ctx, t.conn, userID, 1, &d, now); err != nil {
				return err
			}
			if _, err := t.event(userID, botcontract.EventLayoutUpdated, userID, map[string]any{"version": int64(1), "doc": d}); err != nil {
				return err
			}
			outVer, outDoc, outMerged = 1, &d, false
			return nil
		}

		switch {
		case baseVersion == curVersion:
			d := normalizeLayoutDoc(doc, now)
			newVer := curVersion + 1
			if err := writeLayoutTx(ctx, t.conn, userID, newVer, &d, now); err != nil {
				return err
			}
			if _, err := t.event(userID, botcontract.EventLayoutUpdated, userID, map[string]any{"version": newVer, "doc": d}); err != nil {
				return err
			}
			outVer, outDoc, outMerged = newVer, &d, false
			return nil

		case baseVersion > curVersion:
			return &botcontract.VersionConflictError{CurrentVersion: curVersion, Expected: baseVersion}

		default: // baseVersion < curVersion: three-way merge
			base, ok, berr := getLayoutRevTx(ctx, t.conn, userID, baseVersion)
			if berr != nil {
				return berr
			}
			var mergedDoc botcontract.LayoutDoc
			var conflictID string
			if ok {
				mergedDoc, conflictID = mergeLayoutThreeWay(base, curDoc, doc, now)
			} else {
				mergedDoc, conflictID = mergeLayoutFallback(curDoc, doc, now)
			}
			if conflictID != "" {
				return &botcontract.VersionConflictError{
					CurrentVersion: curVersion,
					Expected:       baseVersion,
					Detail:         "widget " + conflictID + " modified concurrently",
				}
			}
			newVer := curVersion + 1
			if err := writeLayoutTx(ctx, t.conn, userID, newVer, &mergedDoc, now); err != nil {
				return err
			}
			if _, err := t.event(userID, botcontract.EventLayoutUpdated, userID, map[string]any{"version": newVer, "doc": mergedDoc}); err != nil {
				return err
			}
			outVer, outDoc, outMerged = newVer, &mergedDoc, true
			return nil
		}
	})
	if err != nil {
		return 0, nil, false, err
	}
	return outVer, outDoc, outMerged, nil
}

func widgetEqual(a, b botcontract.LayoutWidget) bool {
	return widgetContentEqual(a, b) && a.UpdatedAt == b.UpdatedAt
}

// widgetContentEqual compares widget state ignoring UpdatedAt timestamp.
func widgetContentEqual(a, b botcontract.LayoutWidget) bool {
	if a.ID != b.ID || a.Type != b.Type || a.X != b.X || a.Y != b.Y || a.W != b.W || a.H != b.H ||
		a.Collapsed != b.Collapsed {
		return false
	}
	// Compare Props via JSON to handle nested values.
	ra, _ := json.Marshal(a.Props)
	rb, _ := json.Marshal(b.Props)
	return string(ra) == string(rb)
}

func indexWidgets(ws []botcontract.LayoutWidget) map[string]botcontract.LayoutWidget {
	m := make(map[string]botcontract.LayoutWidget, len(ws))
	for _, w := range ws {
		m[w.ID] = w
	}
	return m
}

// mergeLayoutThreeWay merges incoming doc (user's copy at baseVersion) with cur
// (latest stored doc) using base (stored doc at baseVersion). It returns a
// conflicting widget ID when both sides edited the same widget differently.
func mergeLayoutThreeWay(base, cur, incoming *botcontract.LayoutDoc, now string) (botcontract.LayoutDoc, string) {
	bMap := indexWidgets(base.Widgets)
	cMap := indexWidgets(cur.Widgets)
	iMap := indexWidgets(incoming.Widgets)

	orderedIDs := []string{}
	seen := map[string]bool{}
	for _, w := range incoming.Widgets {
		if !seen[w.ID] {
			seen[w.ID] = true
			orderedIDs = append(orderedIDs, w.ID)
		}
	}
	for _, w := range cur.Widgets {
		if !seen[w.ID] {
			seen[w.ID] = true
			orderedIDs = append(orderedIDs, w.ID)
		}
	}

	outWidgets := make([]botcontract.LayoutWidget, 0, len(orderedIDs))
	for _, id := range orderedIDs {
		bw, bok := bMap[id]
		cw, cok := cMap[id]
		iw, iok := iMap[id]

		switch {
		case !iok:
			// Not present in incoming: keep current server widget (union merge).
			if cok {
				outWidgets = append(outWidgets, cw)
			}
		case !cok:
			// New widget from incoming not in current store.
			w := iw
			if w.UpdatedAt == "" {
				w.UpdatedAt = now
			}
			outWidgets = append(outWidgets, w)
		case !bok:
			// Both sides introduced the same widget ID since base.
			if widgetContentEqual(iw, cw) || compareISO(iw.UpdatedAt, cw.UpdatedAt) > 0 {
				w := iw
				if w.UpdatedAt == "" {
					w.UpdatedAt = now
				}
				outWidgets = append(outWidgets, w)
			} else {
				outWidgets = append(outWidgets, cw)
			}
		default:
			incChanged := !widgetContentEqual(iw, bw)
			curChanged := !widgetContentEqual(cw, bw)
			switch {
			case !incChanged:
				// User did not touch this widget: adopt whatever is in cur.
				outWidgets = append(outWidgets, cw)
			case !curChanged:
				// Only user changed this widget: apply user's version.
				w := iw
				if w.UpdatedAt == "" {
					w.UpdatedAt = now
				}
				outWidgets = append(outWidgets, w)
			case widgetContentEqual(iw, cw):
				// Both made identical content change.
				outWidgets = append(outWidgets, cw)
			default:
				// Both changed the same widget incompatibly.
				return botcontract.LayoutDoc{}, id
			}
		}
	}

	profile := cur.Profile
	if incoming.Profile != "" && (base == nil || incoming.Profile != base.Profile) {
		profile = incoming.Profile
	}
	if profile == "" {
		profile = "desktop"
	}
	collapsedOrder := cur.CollapsedOrder
	if base == nil || !slices.Equal(incoming.CollapsedOrder, base.CollapsedOrder) {
		collapsedOrder = incoming.CollapsedOrder
	}
	return botcontract.LayoutDoc{Profile: profile, Widgets: outWidgets, CollapsedOrder: collapsedOrder}, ""
}

func mergeLayoutFallback(cur, incoming *botcontract.LayoutDoc, now string) (botcontract.LayoutDoc, string) {
	cMap := indexWidgets(cur.Widgets)
	iMap := indexWidgets(incoming.Widgets)
	out := cloneLayoutDoc(incoming)
	result := make([]botcontract.LayoutWidget, 0, len(cMap)+len(iMap))
	seen := map[string]bool{}
	for _, w := range incoming.Widgets {
		seen[w.ID] = true
		cw, ok := cMap[w.ID]
		if !ok || w.UpdatedAt == "" || cw.UpdatedAt == "" || compareISO(w.UpdatedAt, cw.UpdatedAt) >= 0 || widgetEqual(w, cw) {
			nw := w
			if nw.UpdatedAt == "" {
				nw.UpdatedAt = now
			}
			result = append(result, nw)
			continue
		}
		// Incoming widget strictly older than current: conflict unless identical.
		return botcontract.LayoutDoc{}, w.ID
	}
	for _, w := range cur.Widgets {
		if !seen[w.ID] {
			result = append(result, w)
		}
	}
	out.Widgets = result
	if out.Profile == "" {
		out.Profile = cur.Profile
	}
	if out.Profile == "" {
		out.Profile = "desktop"
	}
	return out, ""
}

// GetFocus returns the focus state for userID (zero value Active=false when never set).
func (s *Store) GetFocus(ctx context.Context, userID string) (botcontract.FocusState, error) {
	return getFocusTx(ctx, s.db, userID)
}

func getFocusTx(ctx context.Context, q dbQuerier, userID string) (botcontract.FocusState, error) {
	var active int
	var until, updatedAt string
	err := q.QueryRowContext(ctx, `SELECT active, until, updated_at FROM focus_states WHERE user_id = ?`, userID).Scan(&active, &until, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return botcontract.FocusState{}, nil
	}
	if err != nil {
		return botcontract.FocusState{}, err
	}
	return botcontract.FocusState{Active: active != 0, Until: until, UpdatedAt: updatedAt}, nil
}

// SetFocus sets focus mode and emits focus.updated in the same transaction.
func (s *Store) SetFocus(ctx context.Context, userID string, active bool, until *time.Time) (botcontract.FocusState, error) {
	var out botcontract.FocusState
	err := s.MutateTx(ctx, userID, func(t *Tx) error {
		now := nowISO()
		untilStr := ""
		if until != nil {
			untilStr = timeToISO(*until)
		}
		if _, err := t.conn.ExecContext(ctx,
			`INSERT INTO focus_states (user_id, active, until, updated_at) VALUES (?,?,?,?)
			 ON CONFLICT(user_id) DO UPDATE SET active=excluded.active, until=excluded.until, updated_at=excluded.updated_at`,
			userID, boolToInt(active), untilStr, now); err != nil {
			return err
		}
		out = botcontract.FocusState{Active: active, Until: untilStr, UpdatedAt: now}
		_, err := t.event(userID, botcontract.EventFocusUpdated, userID, out)
		return err
	})
	if err != nil {
		return botcontract.FocusState{}, err
	}
	return out, nil
}

// CreateWakeup inserts a wakeup reminder row. Populates ID/State/CreatedAt/UserID defaults on *w.
func (s *Store) CreateWakeup(ctx context.Context, userID string, w *botcontract.Wakeup) error {
	if w == nil {
		return botcontract.ErrInvalidInput
	}
	return s.MutateTx(ctx, userID, func(t *Tx) error {
		w.UserID = userID
		if w.ID == "" {
			w.ID = newID("wk")
		}
		if w.Kind == "" {
			w.Kind = "reminder"
		}
		if w.State == "" {
			w.State = "pending"
		}
		now := nowISO()
		if w.CreatedAt == "" {
			w.CreatedAt = now
		}
		if w.DueAt == "" {
			w.DueAt = now
		}
		_, err := t.conn.ExecContext(ctx,
			`INSERT INTO wakeups (id, user_id, subject_key, title, due_at, kind, ref_id, state, created_at, done_at) VALUES (?,?,?,?,?,?,?,?,?,?)`,
			w.ID, w.UserID, w.SubjectKey, w.Title, w.DueAt, w.Kind, w.RefID, w.State, w.CreatedAt, w.DoneAt)
		return err
	})
}

// ListWakeups lists wakeups for userID ordered by due_at ascending; zero from/to
// time.Time bounds mean unbounded on that side.
func (s *Store) ListWakeups(ctx context.Context, userID string, from, to time.Time) ([]botcontract.Wakeup, error) {
	return listWakeupsTx(ctx, s.db, userID, from, to)
}

func listWakeupsTx(ctx context.Context, q dbQuerier, userID string, from, to time.Time) ([]botcontract.Wakeup, error) {
	query := `SELECT id, user_id, subject_key, title, due_at, kind, ref_id, state, created_at, done_at FROM wakeups WHERE user_id = ?`
	args := []any{userID}
	if !from.IsZero() {
		query += ` AND due_at >= ?`
		args = append(args, timeToISO(from))
	}
	if !to.IsZero() {
		query += ` AND due_at <= ?`
		args = append(args, timeToISO(to))
	}
	query += ` ORDER BY due_at ASC, rowid ASC`
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []botcontract.Wakeup{}
	for rows.Next() {
		var w botcontract.Wakeup
		if err := rows.Scan(&w.ID, &w.UserID, &w.SubjectKey, &w.Title, &w.DueAt, &w.Kind, &w.RefID, &w.State, &w.CreatedAt, &w.DoneAt); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}
