package botruntime

import (
	"context"
	"time"

	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/botstore"
)

// sweepSnoozedOnce 把所有到期（snooze_until <= now）的 snoozed 卡片转回 needs_you。
func (r *Runtime) sweepSnoozedOnce(ctx context.Context) int {
	now := time.Now().UTC()
	type key struct{ userID, id string }
	seen := map[key]bool{}
	var candidates []botcontract.BotItem

	// 若 store 支持 userID="" 跨用户查询，顺便发现重启前的历史用户。
	if all, err := r.st.ListItems(ctx, "", []string{botcontract.ItemStateSnoozed}); err == nil {
		for _, it := range all {
			if it.UserID == "" {
				continue
			}
			r.noteUser(it.UserID)
			k := key{it.UserID, it.ID}
			if !seen[k] {
				seen[k] = true
				candidates = append(candidates, it)
			}
		}
	}

	for _, uid := range r.knownUserIDs() {
		items, err := r.st.ListItems(ctx, uid, []string{botcontract.ItemStateSnoozed})
		if err != nil {
			continue
		}
		for _, it := range items {
			k := key{uid, it.ID}
			if seen[k] {
				continue
			}
			seen[k] = true
			candidates = append(candidates, it)
		}
	}

	woke := 0
	for _, it := range candidates {
		if it.SnoozeUntil == "" {
			continue
		}
		until, err := time.Parse(time.RFC3339Nano, it.SnoozeUntil)
		if err != nil {
			until, err = time.Parse(time.RFC3339, it.SnoozeUntil)
			if err != nil {
				continue
			}
		}
		if !until.After(now) {
			// UpdateItemState 的状态机不允许 snoozed → needs_you，故用 UpsertItem 唤醒
			// （UpsertItem 内部会按 expectVersion CAS 并发出 item.updated 事件）。
			cp := it
			cp.State = botcontract.ItemStateNeedsYou
			cp.SnoozeUntil = ""
			cp.Resolution = nil
			cp.UpdatedAt = nowStr()
			expect := cp.Version
			uerr := r.st.MutateTx(ctx, it.UserID, func(tx *botstore.Tx) error {
				return tx.UpsertItem(&cp, expect)
			})
			if uerr != nil {
				cp2 := it
				cp2.State = botcontract.ItemStateNeedsYou
				cp2.SnoozeUntil = ""
				cp2.Resolution = nil
				cp2.UpdatedAt = nowStr()
				uerr = r.st.MutateTx(ctx, it.UserID, func(tx *botstore.Tx) error {
					return tx.UpsertItem(&cp2, 0)
				})
			}
			if uerr == nil {
				woke++
			}
		}
	}
	return woke
}
