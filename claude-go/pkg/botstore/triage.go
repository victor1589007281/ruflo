package botstore

import (
	"context"
	"strings"

	"github.com/anthropic/claude-go/pkg/botcontract"
)

// ListTriagingItems 列出处于分诊中的卡片（states 限定，不污染 needs_you 查询）。
func (s *Store) ListTriagingItems(ctx context.Context, userID string) ([]botcontract.BotItem, error) {
	return s.ListItems(ctx, userID, []string{botcontract.ItemStateTriaging})
}

// TransitionTriagingItem 把处于 triaging 的卡片原子流转到目标状态：
// - needs_you：发布到人工拍板（noteAppend 非空时追加到 Body，如 Super Bot 分析与建议）；
// - resolved / superseded：自动收口，写入 Resolution 并关闭该卡片所有 open questions。
// 幂等：若当前已是 toState 直接返回（不追加第二次文案、不涨 version）；
// 若已处于其它非 triaging 状态则返回 ErrInvalidState。expectVersion>0 时做 CAS 校验。
func (s *Store) TransitionTriagingItem(
	ctx context.Context, userID, id string, expectVersion int64,
	toState string, noteAppend string, res *botcontract.Resolution,
) (*botcontract.BotItem, error) {
	switch toState {
	case botcontract.ItemStateNeedsYou, botcontract.ItemStateResolved, botcontract.ItemStateSupersede:
	default:
		return nil, botcontract.ErrInvalidInput
	}
	var out *botcontract.BotItem
	err := s.MutateTx(ctx, userID, func(t *Tx) error {
		cur, err := getItemTx(ctx, t.conn, userID, id)
		if err != nil {
			return err
		}
		if cur.State == toState {
			out = cur
			return nil
		}
		if cur.State != botcontract.ItemStateTriaging {
			return botcontract.ErrInvalidState
		}
		if expectVersion > 0 && expectVersion != cur.Version {
			return &botcontract.VersionConflictError{CurrentVersion: cur.Version, Expected: expectVersion}
		}

		now := nowISO()
		build := func(state string) *botcontract.BotItem {
			upd := *cur
			upd.State = state
			upd.SnoozeUntil = ""
			upd.Version = cur.Version + 1
			upd.UpdatedAt = now
			if state == botcontract.ItemStateNeedsYou {
				if extra := strings.TrimSpace(noteAppend); extra != "" && !strings.Contains(upd.Body, extra) {
					if strings.TrimSpace(upd.Body) == "" {
						upd.Body = extra
					} else {
						upd.Body = upd.Body + "\n\n" + extra
					}
				}
				upd.Resolution = nil
			} else {
				rc := botcontract.Resolution{Action: "answer", Actor: "super-bot", Text: strings.TrimSpace(noteAppend), At: now}
				if state == botcontract.ItemStateSupersede {
					rc.Action = "supersede"
				}
				if res != nil {
					rc = *res
					if rc.At == "" {
						rc.At = now
					}
					if rc.Actor == "" {
						rc.Actor = "super-bot"
					}
					if rc.Text == "" && noteAppend != "" {
						rc.Text = strings.TrimSpace(noteAppend)
					}
				}
				upd.Resolution = &rc
			}
			return &upd
		}

		upd := build(toState)
		if err := updateItemMutableTx(ctx, t.conn, upd); err != nil {
			// 发布时若撞上同一 dedupe_key 的活跃卡部分唯一索引，合并为 superseded 而不是报错卡死。
			if toState == botcontract.ItemStateNeedsYou && isUniqueViolation(err) {
				toState = botcontract.ItemStateSupersede
				noteAppend = "已有相同待拍板卡，分诊合并去重收口"
				upd = build(toState)
				if err2 := updateItemMutableTx(ctx, t.conn, upd); err2 != nil {
					return err2
				}
			} else {
				return err
			}
		}

		if upd.State == botcontract.ItemStateResolved || upd.State == botcontract.ItemStateSupersede {
			ansText := ""
			if upd.Resolution != nil {
				ansText = strings.TrimSpace(upd.Resolution.OptionText)
				if ansText == "" {
					ansText = strings.TrimSpace(upd.Resolution.Text)
				}
			}
			if ansText == "" {
				ansText = "已由 Super Bot 自动处理收口"
			}
			if _, err := t.conn.ExecContext(ctx,
				`UPDATE questions SET state=?, answer_text=?, answered_at=? WHERE user_id=? AND item_id=? AND state=?`,
				botcontract.QuestionStateAnswered, ansText, now, userID, id, botcontract.QuestionStateOpen); err != nil {
				return err
			}
		}

		if err := emitItemUpdatedTx(t, upd); err != nil {
			return err
		}
		out = upd
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
