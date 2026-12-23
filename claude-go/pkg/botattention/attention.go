// Package botattention 提供超级同事云桌面的注意力分级、专注打断判定与晨报摘要纯函数。
package botattention

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/anthropic/claude-go/pkg/botcontract"
)

const maxDigestItemsPerGroup = 10

// TierForItem 返回事项的注意力档位（P0–P3）。
// 显式合法 it.Tier 优先；否则 review→P2、decision/question→P1、其他→P2。
func TierForItem(it botcontract.BotItem) string {
	switch strings.ToUpper(strings.TrimSpace(it.Tier)) {
	case botcontract.TierP0:
		return botcontract.TierP0
	case botcontract.TierP1:
		return botcontract.TierP1
	case botcontract.TierP2:
		return botcontract.TierP2
	case botcontract.TierP3:
		return botcontract.TierP3
	}
	switch strings.TrimSpace(it.Kind) {
	case "review":
		return botcontract.TierP2
	case "decision", "question":
		return botcontract.TierP1
	default:
		return botcontract.TierP2
	}
}

// ShouldInterrupt 判断某档位事项此刻是否应打断用户（弹出/强提醒）。
//   - P0 恒 true（穿透专注）；
//   - focus.Active 且未过期（Until 为空或 now 早于 Until）→ false（静默抑制，事项仍保留在列表，绝不丢）；
//   - 其他（focus 非 active 或 Until 已过期）→ true。
func ShouldInterrupt(tier string, focus botcontract.FocusState, now time.Time) bool {
	if strings.ToUpper(strings.TrimSpace(tier)) == botcontract.TierP0 {
		return true
	}
	if !focus.Active {
		return true
	}
	until := strings.TrimSpace(focus.Until)
	if until == "" {
		return false
	}
	t, err := time.Parse(time.RFC3339Nano, until)
	if err != nil {
		t, err = time.Parse(time.RFC3339, until)
	}
	if err != nil {
		// 解析失败的 Until 视为未设置明确截止时间，保守维持专注免打扰（P0 已穿透）。
		return false
	}
	return !now.Before(t)
}

// SortByAttention 返回按 P0→P3、再按 CreatedAt 升序（同刻按 ID）排序的新切片，不改调用方切片。
func SortByAttention(items []botcontract.BotItem) []botcontract.BotItem {
	out := make([]botcontract.BotItem, len(items))
	copy(out, items)
	sort.SliceStable(out, func(i, j int) bool {
		ri, rj := tierRank(TierForItem(out[i])), tierRank(TierForItem(out[j]))
		if ri != rj {
			return ri < rj
		}
		if out[i].CreatedAt != out[j].CreatedAt {
			return out[i].CreatedAt < out[j].CreatedAt
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func tierRank(tier string) int {
	switch tier {
	case botcontract.TierP0:
		return 0
	case botcontract.TierP1:
		return 1
	case botcontract.TierP2:
		return 2
	default:
		return 3
	}
}

// BuildDigest 生成中文 Markdown「超级同事晨报 / 摘要」。
// 统计待拍板（P0/P1 分组列标题）、待审阅（review）、受阻同事与执行中同事；每组最多列 10 条。
func BuildDigest(items []botcontract.BotItem, subjects []botcontract.Subject, now time.Time) string {
	var active []botcontract.BotItem
	for _, it := range items {
		if it.State == botcontract.ItemStateNeedsYou || it.State == "" {
			active = append(active, it)
		}
	}
	active = SortByAttention(active)

	var (
		p0Items    []botcontract.BotItem
		p1Items    []botcontract.BotItem
		otherDec   []botcontract.BotItem
		reviews    []botcontract.BotItem
	)
	for _, it := range active {
		if it.Kind == "review" {
			reviews = append(reviews, it)
			continue
		}
		switch TierForItem(it) {
		case botcontract.TierP0:
			p0Items = append(p0Items, it)
		case botcontract.TierP1:
			p1Items = append(p1Items, it)
		default:
			otherDec = append(otherDec, it)
		}
	}
	decisionCount := len(p0Items) + len(p1Items) + len(otherDec)
	reviewCount := len(reviews)

	var blockedSubs, runningSubs []botcontract.Subject
	for _, s := range subjects {
		switch s.State {
		case botcontract.SubjectBlocked:
			blockedSubs = append(blockedSubs, s)
		case botcontract.SubjectRunning:
			runningSubs = append(runningSubs, s)
		}
	}

	var b strings.Builder
	b.WriteString("# 🐾 超级同事晨报 / 摘要\n\n")
	if !now.IsZero() {
		b.WriteString(fmt.Sprintf("_生成时间：%s_\n\n", now.Format("2006-01-02 15:04 MST")))
	}
	b.WriteString(fmt.Sprintf("**概览**：待拍板 **%d** 项 · 待审阅 **%d** 项 · 受阻同事 **%d** 位 · 执行中同事 **%d** 位\n\n",
		decisionCount, reviewCount, len(blockedSubs), len(runningSubs)))

	// 待拍板
	b.WriteString(fmt.Sprintf("## 待你拍板（%d 项）\n\n", decisionCount))
	if decisionCount == 0 {
		b.WriteString("暂无需要你拍板的决策事项。\n\n")
	} else {
		writeTierGroup(&b, "🔴 P0 紧急事项", p0Items)
		writeTierGroup(&b, "🟠 P1 决策事项", p1Items)
		writeTierGroup(&b, "其他决策事项", otherDec)
	}

	// 待审阅
	b.WriteString(fmt.Sprintf("## 待审阅（%d 项）\n\n", reviewCount))
	if reviewCount == 0 {
		b.WriteString("暂无待审阅的报告或产物。\n\n")
	} else {
		writeItemLines(&b, reviews)
		b.WriteString("\n")
	}

	// 同事状态
	b.WriteString("## 同事动态\n\n")
	b.WriteString(fmt.Sprintf("- 受阻同事：**%d** 位\n", len(blockedSubs)))
	if len(blockedSubs) > 0 {
		writeSubjectLines(&b, blockedSubs, "受阻")
	}
	b.WriteString(fmt.Sprintf("- 执行中同事：**%d** 位\n", len(runningSubs)))
	if len(runningSubs) > 0 {
		writeSubjectLines(&b, runningSubs, "执行中")
	}

	if decisionCount == 0 && reviewCount == 0 {
		b.WriteString("\n☕ 当前没有积压事项，一切井然有序。你可以安心专注，或点击「派活」招募新同事。\n")
	}
	return b.String()
}

func writeTierGroup(b *strings.Builder, heading string, items []botcontract.BotItem) {
	if len(items) == 0 {
		return
	}
	b.WriteString(fmt.Sprintf("### %s（%d 项）\n\n", heading, len(items)))
	writeItemLines(b, items)
	b.WriteString("\n")
}

func writeItemLines(b *strings.Builder, items []botcontract.BotItem) {
	for i, it := range items {
		if i >= maxDigestItemsPerGroup {
			b.WriteString(fmt.Sprintf("- …其余 %d 项请在桌面查看\n", len(items)-maxDigestItemsPerGroup))
			break
		}
		title := strings.TrimSpace(it.Title)
		if title == "" {
			title = "（无标题事项）"
		}
		line := fmt.Sprintf("- **%s**", title)
		if strings.TrimSpace(it.Meta) != "" {
			line += "（" + strings.TrimSpace(it.Meta) + "）"
		}
		if it.Irreversible {
			line += " ⚠️不可逆"
		}
		b.WriteString(line + "\n")
	}
}

func writeSubjectLines(b *strings.Builder, subs []botcontract.Subject, label string) {
	for i, s := range subs {
		if i >= maxDigestItemsPerGroup {
			b.WriteString(fmt.Sprintf("  - …其余 %d 位%s同事从略\n", len(subs)-maxDigestItemsPerGroup, label))
			break
		}
		name := strings.TrimSpace(s.Name)
		if name == "" {
			name = s.Key
		}
		extra := ""
		if strings.TrimSpace(s.Bubble) != "" {
			extra = "：" + strings.TrimSpace(s.Bubble)
		}
		b.WriteString(fmt.Sprintf("  - %s（%s）%s\n", name, label, extra))
	}
}
