// Package memsync 把 Claude Code 的记忆文件（frontmatter + Markdown）同步进 memd。
//
// 设计约束（memory-experience-system-design.md §10.1 / §11）：
//   - 记忆文件保持原生，本包只读，绝不回写；
//   - 先脱敏再导入，密钥命中即隔离并只报告路径；
//   - id 由路径哈希派生、write_id 由路径 + 内容哈希派生，保证幂等；
//   - 同步器不得自封权威，trust 一律 observed。
//
// 依赖只用标准库：frontmatter 是受限 YAML 子集（key: value 标量、简单列表、
// 以及 metadata 这类一层嵌套 map），不引入 YAML 库。
package memsync

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// FrontMatter 是解析后的 frontmatter 顶层键值。
type FrontMatter map[string]any

// ErrNoFrontMatter 表示文件没有合法的 frontmatter 区块。
var ErrNoFrontMatter = errors.New("no frontmatter")

// ErrUnterminatedFrontMatter 表示文件以 `---` 开头却没有闭合行。
// 它与"完全没有 frontmatter"必须区分: 前者是坏文件 (正文会被文件头污染),
// 后者是合法的纯 Markdown 记忆, 可以按正文导入。
var ErrUnterminatedFrontMatter = fmt.Errorf("%w: unterminated block", ErrNoFrontMatter)

// SplitFrontMatter 把文件内容拆成 frontmatter 原文与正文。
// 仅接受文件开头（允许前导空行）的 `---` 区块。
func SplitFrontMatter(content string) (yamlText, body string, err error) {
	// 统一换行，避免 CRLF 干扰闭合行判断。
	normalized := strings.ReplaceAll(content, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")
	i := 0
	for i < len(lines) && strings.TrimSpace(lines[i]) == "" {
		i++
	}
	if i >= len(lines) || strings.TrimRight(lines[i], " \t") != "---" {
		return "", content, ErrNoFrontMatter
	}
	start := i + 1
	for j := start; j < len(lines); j++ {
		if strings.TrimRight(lines[j], " \t") == "---" {
			return strings.Join(lines[start:j], "\n"), strings.Join(lines[j+1:], "\n"), nil
		}
	}
	return "", content, ErrUnterminatedFrontMatter
}

// Parse 返回 frontmatter 与正文。没有 frontmatter 时返回 ErrNoFrontMatter。
func Parse(content string) (FrontMatter, string, error) {
	yamlText, body, err := SplitFrontMatter(content)
	if err != nil {
		return nil, body, err
	}
	fm, err := ParseYAMLSubset(yamlText)
	if err != nil {
		return nil, body, err
	}
	// 闭合 --- 后通常紧跟一个空行，去掉它但保留正文内部换行。
	body = strings.TrimPrefix(body, "\n")
	return fm, body, nil
}

type pendingKey struct {
	parent map[string]any
	key    string
	indent int
}

// ParseYAMLSubset 解析受限 YAML：
//   - `key: scalar`
//   - 嵌套 map（缩进，最多任意层但只用于 metadata 等一层）
//   - 简单列表（`- value`）与行内列表 `[a, b]`
//   - 双引号字符串支持基础转义，单引号按字面处理
//
// 不支持：多行标量、锚点/别名、复杂对象、注释行尾（`#` 只在行首生效）。
func ParseYAMLSubset(text string) (FrontMatter, error) {
	root := map[string]any{}
	type frame struct {
		indent int
		m      map[string]any
	}
	stack := []frame{{indent: -1, m: root}}
	var pending *pendingKey

	for _, raw := range strings.Split(text, "\n") {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		if strings.HasPrefix(strings.TrimSpace(raw), "#") {
			continue
		}
		indent := leadingSpaces(raw)
		line := strings.TrimSpace(raw)

		// 弹出比当前行更深的 frame；frame.indent 记录的是该 map 父键的缩进。
		for len(stack) > 1 && indent <= stack[len(stack)-1].indent {
			stack = stack[:len(stack)-1]
		}
		top := stack[len(stack)-1].m

		if strings.HasPrefix(line, "- ") || line == "-" {
			if pending == nil {
				return nil, fmt.Errorf("list item without key: %q", line)
			}
			item := strings.TrimSpace(strings.TrimPrefix(line, "-"))
			lst, _ := pending.parent[pending.key].([]any)
			lst = append(lst, parseScalar(item))
			pending.parent[pending.key] = lst
			continue
		}

		colon := strings.Index(line, ":")
		if colon <= 0 {
			return nil, fmt.Errorf("invalid frontmatter line: %q", line)
		}
		key := strings.TrimSpace(line[:colon])
		key = unquote(key)
		val := strings.TrimSpace(line[colon+1:])

		// pending 空值键：若下一行缩进更深，说明是嵌套 map；否则它是空值。
		if pending != nil {
			if indent > pending.indent {
				child := map[string]any{}
				pending.parent[pending.key] = child
				stack = append(stack, frame{indent: pending.indent, m: child})
				top = child
			}
			pending = nil
		}

		if val == "" {
			pending = &pendingKey{parent: top, key: key, indent: indent}
			continue
		}
		top[key] = parseScalar(val)
	}
	return FrontMatter(root), nil
}

func leadingSpaces(s string) int {
	n := 0
	for n < len(s) && s[n] == ' ' {
		n++
	}
	return n
}

func parseScalar(s string) any {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		inner := strings.TrimSpace(s[1 : len(s)-1])
		if inner == "" {
			return []any{}
		}
		parts := strings.Split(inner, ",")
		out := make([]any, 0, len(parts))
		for _, p := range parts {
			out = append(out, parseScalar(strings.TrimSpace(p)))
		}
		return out
	}
	switch strings.ToLower(s) {
	case "true":
		return true
	case "false":
		return false
	case "null", "~":
		return nil
	}
	if isQuoted(s) {
		return unquote(s)
	}
	// 数字只在明确是整数/浮点时转换，避免把 "1.2.3" 之类误判。
	if i, err := strconv.ParseInt(s, 10, 64); err == nil {
		return i
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil && strings.ContainsAny(s, ".eE") {
		return f
	}
	return s
}

func isQuoted(s string) bool {
	return len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\''))
}

func unquote(s string) string {
	s = strings.TrimSpace(s)
	if !isQuoted(s) {
		return s
	}
	if s[0] == '\'' {
		return strings.ReplaceAll(s[1:len(s)-1], "''", "'")
	}
	if v, err := strconv.Unquote(s); err == nil {
		return v
	}
	return s[1 : len(s)-1]
}

// String 读取顶层字符串值。
func (f FrontMatter) String(key string) string {
	v, ok := f[key]
	if !ok || v == nil {
		return ""
	}
	switch t := v.(type) {
	case string:
		return t
	case int64:
		return strconv.FormatInt(t, 10)
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(t)
	default:
		return ""
	}
}

// NestedString 读取嵌套 map 中的字符串值，如 NestedString("metadata", "type")。
func (f FrontMatter) NestedString(path ...string) string {
	var cur any = map[string]any(f)
	for _, key := range path {
		m, ok := cur.(map[string]any)
		if !ok {
			return ""
		}
		cur, ok = m[key]
		if !ok {
			return ""
		}
	}
	s, _ := cur.(string)
	return s
}

// Map 返回某个键下的嵌套 map（不存在时返回 nil）。
func (f FrontMatter) Map(key string) map[string]any {
	m, _ := f[key].(map[string]any)
	return m
}

// Strings 把标量或列表统一读成字符串切片。
func (f FrontMatter) Strings(key string) []string {
	v, ok := f[key]
	if !ok || v == nil {
		return nil
	}
	switch t := v.(type) {
	case string:
		return []string{t}
	case []any:
		out := make([]string, 0, len(t))
		for _, item := range t {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}
