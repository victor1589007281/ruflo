package botcontract

import (
	"encoding/json"
	"errors"
	"io"
	"strings"
)

// ReportParts 是从同事/Super Bot 原始回复中解析出的报告内容。
// Markdown 为去掉契约 JSON 包装后的正文，Summary 为一句话摘要，IsJSON 表示是否识别到契约 JSON。
type ReportParts struct {
	Markdown string `json:"markdown"`
	Summary  string `json:"summary"`
	IsJSON   bool   `json:"isJson"`
}

// ParseReportMarkdown 识别以下三种契约 JSON 形态并提取 markdown / summary：
//  1. 裸契约 JSON：{"kind":"ready|blocked|...","summary":"...","markdown":"..."}（也兼容 done:true 形态）；
//  2. ```json ... ``` 代码围栏包裹的契约 JSON；
//  3. 正文前导说明文字 + 尾部契约 JSON（契约 JSON 位于末尾且完整闭合）。
//
// 普通 Markdown / 文本原样返回 Markdown=raw、IsJSON=false。
func ParseReportMarkdown(raw string) ReportParts {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ReportParts{Markdown: raw}
	}

	// 1) 整段就是 JSON 对象
	if strings.HasPrefix(trimmed, "{") {
		if parts, ok := parseReportJSONObject(trimmed); ok {
			if parts.Markdown == "" {
				parts.Markdown = firstNonEmpty(parts.Summary, raw)
			}
			return parts
		}
	}

	// 2) ```json ... ``` 围栏（优先最后一个含契约字段的围栏）
	if parts, fenceStart, ok := parseFencedReportJSON(trimmed); ok {
		if parts.Markdown == "" {
			prefix := strings.TrimSpace(trimmed[:fenceStart])
			parts.Markdown = firstNonEmpty(parts.Markdown, prefix, parts.Summary, raw)
		}
		return parts
	}

	// 3) 尾部契约 JSON：从后往前尝试每个 '{' 起始到串尾的子串。
	for i := len(trimmed) - 1; i >= 0; i-- {
		if trimmed[i] != '{' {
			continue
		}
		suffix := trimmed[i:]
		parts, ok := parseReportJSONObject(suffix)
		if !ok {
			continue
		}
		prefix := strings.TrimSpace(trimmed[:i])
		if parts.Markdown == "" {
			if prefix != "" {
				parts.Markdown = prefix
			} else if parts.Summary != "" {
				parts.Markdown = parts.Summary
			} else {
				parts.Markdown = raw
			}
		}
		return parts
	}

	return ReportParts{Markdown: raw}
}

// ReportKind 提取契约 JSON 中的 kind 字段（如 ready / blocked）；非契约 JSON 返回空串。
func ReportKind(raw string) string {
	trimmed := strings.TrimSpace(raw)
	candidates := []string{trimmed}
	if idx := strings.LastIndex(trimmed, "\n{"); idx >= 0 {
		candidates = append([]string{strings.TrimSpace(trimmed[idx+1:])}, candidates...)
	}
	// 围栏里的 kind 也兜底识别
	for _, c := range candidates {
		if m, ok := unmarshalReportMap(c); ok {
			if k, _ := m["kind"].(string); k != "" {
				return strings.ToLower(strings.TrimSpace(k))
			}
		}
	}
	if parts := ParseReportMarkdown(raw); parts.IsJSON {
		// 二次在原文中宽松查找 "kind":"..."（例如 ```json 围栏包裹）
		for _, m := range extractAllJSONObjectMaps(trimmed) {
			if k, ok := m["kind"].(string); ok && strings.TrimSpace(k) != "" {
				return strings.ToLower(strings.TrimSpace(k))
			}
		}
	}
	return ""
}

func parseReportJSONObject(s string) (ReportParts, bool) {
	m, ok := unmarshalReportMap(s)
	if !ok {
		return ReportParts{}, false
	}
	if !isReportObject(m) {
		return ReportParts{}, false
	}
	md, _ := m["markdown"].(string)
	sum, _ := m["summary"].(string)
	return ReportParts{
		Markdown: strings.TrimSpace(md),
		Summary:  strings.TrimSpace(sum),
		IsJSON:   true,
	}, true
}

func unmarshalReportMap(s string) (map[string]any, bool) {
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil || m == nil {
		return nil, false
	}
	// 确保后面只有空白（尾随其他 JSON 或垃圾文本都不算单个 JSON 对象）
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, false
	}
	return m, true
}

func isReportObject(m map[string]any) bool {
	if _, hasMD := m["markdown"]; hasMD {
		return true
	}
	if _, hasKind := m["kind"]; hasKind {
		if _, hasSum := m["summary"]; hasSum {
			return true
		}
	}
	if done, ok := m["done"].(bool); ok && done {
		if _, hasSum := m["summary"]; hasSum {
			return true
		}
	}
	return false
}

func parseFencedReportJSON(s string) (ReportParts, int, bool) {
	rest := s
	base := 0
	var found *ReportParts
	foundIdx := -1
	for {
		start := strings.Index(rest, "```")
		if start < 0 {
			break
		}
		afterOpen := rest[start+3:]
		nl := strings.IndexByte(afterOpen, '\n')
		if nl < 0 {
			break
		}
		lang := strings.ToLower(strings.TrimSpace(afterOpen[:nl]))
		body := afterOpen[nl+1:]
		end := strings.Index(body, "```")
		if end < 0 {
			break
		}
		if lang == "json" || lang == "" {
			if parts, ok := parseReportJSONObject(strings.TrimSpace(body[:end])); ok {
				p := parts
				found = &p
				foundIdx = base + start
			}
		}
		consumed := len(afterOpen) - len(body) + end + 3
		rest = rest[consumed:]
		base += consumed
	}
	if found != nil {
		return *found, foundIdx, true
	}
	return ReportParts{}, -1, false
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func extractAllJSONObjectMaps(s string) []map[string]any {
	var out []map[string]any
	for i := 0; i < len(s); i++ {
		if s[i] != '{' {
			continue
		}
		depth := 0
		inStr := false
		esc := false
		for j := i; j < len(s); j++ {
			c := s[j]
			if inStr {
				if esc {
					esc = false
				} else if c == '\\' {
					esc = true
				} else if c == '"' {
					inStr = false
				}
				continue
			}
			switch c {
			case '"':
				inStr = true
			case '{':
				depth++
			case '}':
				depth--
				if depth == 0 {
					if m, ok := unmarshalReportMap(s[i : j+1]); ok {
						out = append(out, m)
					}
					i = j
					goto nextOuter
				}
			}
		}
	nextOuter:
	}
	return out
}
