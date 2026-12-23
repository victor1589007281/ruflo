// Package botinbox 提供超级同事云桌面的收件箱纯工具：稳定去重键、唯一 ID
// 以及模型结果卡（ResultCard）的严格校验与规整。
package botinbox

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/anthropic/claude-go/pkg/botcontract"
)

const (
	maxTitleRunes    = 120
	maxSummaryRunes  = 2000
	maxListItemRunes = 200
	maxListItems     = 20
)

var fallbackCounter atomic.Uint64

// BuildDedupeKey 用 \x1f（单元分隔符）拼接 parts 后做 sha256，取 hex 前 24 字符。
// 顺序敏感且确定性：不同 parts 组合（如 ["a","bc"] 与 ["ab","c"]）因分隔符不会碰撞。
func BuildDedupeKey(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x1f")))
	return "dk_" + hex.EncodeToString(sum[:])[:24]
}

// NewID 生成 "<prefix>_<32 hex>" 形式的随机 ID（16 字节 crypto/rand）。
// crypto/rand 读取失败时退化为纳秒时间戳 + 原子递增计数，保证进程内唯一且不返回空串。
func NewID(prefix string) string {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err == nil {
		return prefix + "_" + hex.EncodeToString(buf[:])
	}
	fallbackCounter.Add(1)
	return fmt.Sprintf("%s_%x%x", prefix, time.Now().UnixNano(), fallbackCounter.Load())
}

// ValidateResultCard 解析并校验模型产出的 ResultCard JSON。
//
// 纪律：
//   - 根必须是 JSON object，不允许数组/null/标量或尾随垃圾；
//   - 允许模型附带额外注释字段（不开 DisallowUnknownFields），但类型错误（如 metrics
//     传字符串而非数组）一律拒绝并包装 botcontract.ErrInvalidInput；
//   - title / summary 去空白后必填，超长按 rune 截断（120 / 2000）；
//   - verdict 空则允许，非空大小写归一为小写且必须属于 pass|fail|info；
//   - metrics/checks/risks/artifacts 过滤空白元素、单条截断 200 rune、每列最多 20 条。
func ValidateResultCard(raw []byte) (*botcontract.ResultCard, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, fmt.Errorf("%w: result card must be a JSON object", botcontract.ErrInvalidInput)
	}

	var card botcontract.ResultCard
	if err := json.Unmarshal(trimmed, &card); err != nil {
		return nil, fmt.Errorf("%w: invalid result card JSON: %v", botcontract.ErrInvalidInput, err)
	}
	// 确认整个输入只有一个 JSON 值（json.Unmarshal 已拒绝尾随非空白字符，这里再防 null 等边角）。
	if string(trimmed) == "null" {
		return nil, fmt.Errorf("%w: result card must not be null", botcontract.ErrInvalidInput)
	}

	card.Title = truncateRunes(strings.TrimSpace(card.Title), maxTitleRunes)
	if card.Title == "" {
		return nil, fmt.Errorf("%w: result card title is required", botcontract.ErrInvalidInput)
	}
	card.Summary = truncateRunes(strings.TrimSpace(card.Summary), maxSummaryRunes)
	if card.Summary == "" {
		return nil, fmt.Errorf("%w: result card summary is required", botcontract.ErrInvalidInput)
	}

	verdict := strings.ToLower(strings.TrimSpace(card.Verdict))
	switch verdict {
	case "":
		card.Verdict = ""
	case "pass", "fail", "info":
		card.Verdict = verdict
	default:
		return nil, fmt.Errorf("%w: invalid result card verdict %q (want pass|fail|info)", botcontract.ErrInvalidInput, card.Verdict)
	}

	card.Metrics = cleanStringList(card.Metrics)
	card.Checks = cleanStringList(card.Checks)
	card.Risks = cleanStringList(card.Risks)
	card.Artifacts = cleanStringList(card.Artifacts)

	return &card, nil
}

func cleanStringList(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, s := range in {
		t := strings.TrimSpace(s)
		if t == "" {
			continue
		}
		out = append(out, truncateRunes(t, maxListItemRunes))
		if len(out) >= maxListItems {
			break
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func truncateRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	r := []rune(s)
	return string(r[:max])
}
