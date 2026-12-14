package edg

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
)

// 运行时引用把一个前驱节点的公开回执填进当前节点的参数里。
//
// 语法刻意只有一种形态: ${节点id.stdout} / ${节点id.stderr} / ${节点id.exit_code}。
// 不做表达式、不做模板引擎 —— 决策图的价值是"参数在提交时就可确定", 引用只是
// 把"可确定"从字面量放宽到"上一步的真实输出"。
var refPattern = regexp.MustCompile(`\$\{([^}]*)\}`)

// forbiddenRefMarkers 仍然拒绝其它模板语法。它们没有确定的求值语义, 放行只会
// 让模型以为引擎支持一套并不存在的模板语言。
var forbiddenRefMarkers = []string{"{{", "$last", "$prev", "$from"}

// Ref 是一个已解析的运行时引用。
type Ref struct {
	NodeID string
	Field  string // stdout / stderr / exit_code
}

const (
	refFieldStdout   = "stdout"
	refFieldStderr   = "stderr"
	refFieldExitCode = "exit_code"
)

// 引用值的大小上限。回执本身会被工具截断, 但 Bash 的 stdout 可能很大, 而一段
// 巨大的值塞进命令行或写内容既没有可执行意义, 也会让 JSON 编码成为新的内存尖峰。
const (
	defaultRefMaxBytes      int64 = 256 << 10 // 单个引用值 256 KiB
	defaultRefTotalMaxBytes int64 = 1 << 20   // 全部替换完成后 1 MiB
)

func refLimit(env string, fallback int64) int64 {
	if raw := strings.TrimSpace(os.Getenv(env)); raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n > 0 {
			return n
		}
	}
	return fallback
}

// HasRefs 快速判断参数里是否可能出现运行时引用。
func HasRefs(raw json.RawMessage) bool {
	return strings.Contains(string(raw), "${")
}

// parseRefBody 从 ${...} 的内层文本解析出 (节点, 字段)。
//
// 用"后缀匹配"而不是完整正则限制节点 id 的字符集: 图里已有的节点 id 可能包含
// 空格或中文, 引用语法不应该反过来迫使他们改名。
func parseRefBody(body string) (Ref, bool) {
	for _, f := range []string{refFieldStdout, refFieldStderr, refFieldExitCode} {
		suffix := "." + f
		if strings.HasSuffix(body, suffix) {
			id := strings.TrimSuffix(body, suffix)
			if id == "" {
				return Ref{}, false
			}
			return Ref{NodeID: id, Field: f}, true
		}
	}
	return Ref{}, false
}

// checkRefSyntax 校验参数里的引用语法, 并返回收集到的引用。
//
// 与旧的"字面闭合"检查一样保留两条边界: 参数里不能出现其它模板标记, 对象的
// 键也不能是动态的 —— 键名是结构, 不是数据。
func checkRefSyntax(raw json.RawMessage) ([]Ref, error) {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, fmt.Errorf("参数不是合法 JSON: %w", err)
	}
	var refs []Ref
	if err := walkStrings(v, func(s string) error {
		for _, m := range forbiddenRefMarkers {
			if strings.Contains(s, m) {
				return fmt.Errorf("参数含运行时引用 %q, 不满足字面闭合", m)
			}
		}
		matches := refPattern.FindAllStringSubmatchIndex(s, -1)
		if open := strings.Count(s, "${"); open > len(matches) {
			return fmt.Errorf("参数含未闭合的运行时引用 ${; 引用必须写成 ${节点id.stdout} / ${节点id.stderr} / ${节点id.exit_code}")
		}
		for _, loc := range matches {
			body := s[loc[2]:loc[3]]
			ref, ok := parseRefBody(body)
			if !ok {
				return fmt.Errorf("参数含无法解析的运行时引用 ${%s}; 引用只能写成 ${节点id.stdout} / ${节点id.stderr} / ${节点id.exit_code}", body)
			}
			refs = append(refs, ref)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if err := walkKeys(v); err != nil {
		return nil, err
	}
	return refs, nil
}

// walkKeys 拒绝动态键 (以 $ 开头)。
func walkKeys(v any) error {
	switch x := v.(type) {
	case []any:
		for _, e := range x {
			if err := walkKeys(e); err != nil {
				return err
			}
		}
	case map[string]any:
		for k, e := range x {
			if strings.HasPrefix(k, "$") {
				return fmt.Errorf("参数含引用键 %q, 不满足字面闭合", k)
			}
			if err := walkKeys(e); err != nil {
				return err
			}
		}
	}
	return nil
}

func walkStrings(v any, fn func(string) error) error {
	switch x := v.(type) {
	case string:
		return fn(x)
	case []any:
		for _, e := range x {
			if err := walkStrings(e, fn); err != nil {
				return err
			}
		}
	case map[string]any:
		for _, e := range x {
			if err := walkStrings(e, fn); err != nil {
				return err
			}
		}
	}
	return nil
}

// CollectRefs 返回参数里的全部引用 (语法错误时返回 error)。
func CollectRefs(raw json.RawMessage) ([]Ref, error) {
	if !HasRefs(raw) {
		return nil, nil
	}
	return checkRefSyntax(raw)
}

// resolveRefValue 取一个引用的值。只允许已成功执行的前驱节点 —— 回执不存在
// 或节点失败时没有"上一步输出"可引用。
func resolveRefValue(st *RunState, ref Ref) (string, error) {
	if st == nil {
		return "", fmt.Errorf("引用 %s.%s 时状态不存在", ref.NodeID, ref.Field)
	}
	if !st.Succeeded[ref.NodeID] {
		return "", fmt.Errorf("引用节点 %q 尚未成功执行, 不能读取它的 %s", ref.NodeID, ref.Field)
	}
	r := st.Receipts[ref.NodeID]
	if r == nil {
		return "", fmt.Errorf("引用节点 %q 没有工具回执", ref.NodeID)
	}
	switch ref.Field {
	case refFieldStdout:
		return r.Stdout, nil
	case refFieldStderr:
		return r.Stderr, nil
	case refFieldExitCode:
		if r.ExitCode == nil {
			return "", fmt.Errorf("引用节点 %q 的回执没有 exit_code", ref.NodeID)
		}
		return strconv.Itoa(*r.ExitCode), nil
	default:
		return "", fmt.Errorf("不支持的引用字段 %q", ref.Field)
	}
}

// ResolveArgs 把节点参数里的运行时引用替换成前驱回执的真实值。
//
// 替换发生在解码后的字符串上, 再由 json.Marshal 统一转义 —— 回执里的引号、
// 换行、反斜杠不会破坏参数结构。没有引用的节点原样返回, 不经历一次多余的
// JSON 往返 (那会改变键序, 也会让原生批次的字面匹配无谓地多一条失败路径)。
func ResolveArgs(st *RunState, n *Node) (json.RawMessage, error) {
	if n == nil {
		return nil, fmt.Errorf("节点为空")
	}
	if !HasRefs(n.LiteralArgs) {
		return n.LiteralArgs, nil
	}
	var v any
	if err := json.Unmarshal(n.LiteralArgs, &v); err != nil {
		return nil, fmt.Errorf("节点 %s 参数不是合法 JSON: %w", n.ID, err)
	}
	perValue := refLimit("CLAUDE_GO_EDG_REF_MAX_BYTES", defaultRefMaxBytes)
	totalLimit := refLimit("CLAUDE_GO_EDG_REF_TOTAL_MAX_BYTES", defaultRefTotalMaxBytes)
	total := 0
	out, err := substituteValue(v, func(ref Ref) (string, error) {
		val, err := resolveRefValue(st, ref)
		if err != nil {
			return "", err
		}
		if int64(len(val)) > perValue {
			return "", fmt.Errorf("引用 %s.%s 的值 %d 字节, 超过单值上限 %d", ref.NodeID, ref.Field, len(val), perValue)
		}
		if strings.IndexByte(val, 0) >= 0 {
			return "", fmt.Errorf("引用 %s.%s 的值含 NUL 字节, 不能作为工具参数", ref.NodeID, ref.Field)
		}
		total += len(val)
		if int64(total) > totalLimit {
			return "", fmt.Errorf("引用替换后的总大小超过上限 %d 字节", totalLimit)
		}
		return val, nil
	})
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(out)
	if err != nil {
		return nil, fmt.Errorf("节点 %s 参数编码失败: %w", n.ID, err)
	}
	return b, nil
}

// SanitizeRefs 用固定占位符替换引用, 供**提交时**的静态判定使用。
//
// 静态检查要回答的是"这条命令的形状是否只读", 而不是"这次具体的输出是否只读";
// 真实值可能包含引号或分号, 但那是运行时的事 —— 执行前引擎会拿解析后的参数
// 再做一次只读检查。
func SanitizeRefs(raw json.RawMessage) json.RawMessage {
	if !HasRefs(raw) {
		return raw
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return raw
	}
	out, err := substituteValue(v, func(Ref) (string, error) { return "edgref", nil })
	if err != nil {
		return raw
	}
	b, err := json.Marshal(out)
	if err != nil {
		return raw
	}
	return b
}

func substituteValue(v any, fn func(Ref) (string, error)) (any, error) {
	switch x := v.(type) {
	case string:
		return replaceRefsInString(x, fn)
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			r, err := substituteValue(e, fn)
			if err != nil {
				return nil, err
			}
			out[i] = r
		}
		return out, nil
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			r, err := substituteValue(e, fn)
			if err != nil {
				return nil, err
			}
			out[k] = r
		}
		return out, nil
	default:
		return v, nil
	}
}

func replaceRefsInString(s string, fn func(Ref) (string, error)) (string, error) {
	if !strings.Contains(s, "${") {
		return s, nil
	}
	locs := refPattern.FindAllStringSubmatchIndex(s, -1)
	if len(locs) == 0 {
		return "", fmt.Errorf("参数含无法解析的运行时引用")
	}
	var b strings.Builder
	last := 0
	for _, loc := range locs {
		body := s[loc[2]:loc[3]]
		ref, ok := parseRefBody(body)
		if !ok {
			return "", fmt.Errorf("参数含无法解析的运行时引用 ${%s}", body)
		}
		val, err := fn(ref)
		if err != nil {
			return "", err
		}
		b.WriteString(s[last:loc[0]])
		b.WriteString(val)
		last = loc[1]
	}
	b.WriteString(s[last:])
	return b.String(), nil
}
