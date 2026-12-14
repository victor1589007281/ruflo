package memsync

import (
	"regexp"
	"strings"
)

// systemAlias 把一个系统名与它的别名绑定。canonical 写入 memd scope。
type systemAlias struct {
	canonical string
	aliases   []string
}

// knownSystems 是迁移期的轻量系统名清单。真正的实体注册表在 memd 侧（§6.3）；
// 这里只用于给同步进来的历史记忆推断 scope。宁可推断不足，不可硬塞：
// 未命中的一律进 unknown 域，仍可被显式检索的全局通道找到（§8.1）。
var knownSystems = []systemAlias{
	{canonical: "LogDB", aliases: []string{"logdb", "log-db"}},
	{canonical: "InnoDB", aliases: []string{"innodb", "mysql", "mysql-ha"}},
	{canonical: "agentDB", aliases: []string{"agentdb", "agent db", "agent-db"}},
	{canonical: "claude-go", aliases: []string{"claude-go", "claudego", "claude go"}},
	{canonical: "webapp", aliases: []string{"webapp", "web-app"}},
	{canonical: "CodeIntel", aliases: []string{"codeintel", "code intel", "gitnexus", "graphify"}},
	{canonical: "DiagramForge", aliases: []string{"diagramforge", "poster-2d", "poster2d", "图锻"}},
	{canonical: "GCS", aliases: []string{"gcs-engine", "gcs"}},
	{canonical: "k8s", aliases: []string{"kubernetes", "k8s"}},
	{canonical: "nexus", aliases: []string{"nexus-core", "nexusd", "nxs"}},
	{canonical: "swarm-intel", aliases: []string{"swarm-intel", "swarm"}},
	{canonical: "AskForge", aliases: []string{"askforge", "ask-forge"}},
	{canonical: "PlanningForge", aliases: []string{"planningforge", "planning-forge"}},
	{canonical: "DBK8SNet", aliases: []string{"dbk8snet", "dbk8s-net"}},
	{canonical: "HaKit", aliases: []string{"hakit"}},
	{canonical: "Ollama", aliases: []string{"ollama", "ollaya"}},
	{canonical: "OpenCode", aliases: []string{"opencode", "open-code"}},
	{canonical: "Gitee", aliases: []string{"gitee"}},
	{canonical: "GitHub", aliases: []string{"github"}},
}

// asciiWord 为 ASCII 别名加词边界，避免 "gcs" 命中 "logs"。
var asciiWord = regexp.MustCompile(`[a-z0-9]`)

func aliasMatches(text, alias string) bool {
	lower := strings.ToLower(text)
	alias = strings.ToLower(alias)
	if alias == "" {
		return false
	}
	if !asciiWord.MatchString(alias) {
		// 中文等非 ASCII 别名直接包含匹配。
		return strings.Contains(lower, alias)
	}
	idx := 0
	for {
		pos := strings.Index(lower[idx:], alias)
		if pos < 0 {
			return false
		}
		start := idx + pos
		end := start + len(alias)
		leftOK := start == 0 || !isAlnum(lower[start-1])
		rightOK := end == len(lower) || !isAlnum(lower[end])
		if leftOK && rightOK {
			return true
		}
		idx = start + 1
	}
}

func isAlnum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

// InferScope 从 name/description 推断系统 scope。
// 返回：scope 列表（最多 3 个）、置信度、是否 unknown。
//
// 置信度：name 命中 0.85，仅 description 命中 0.65，两者都命中 0.9；
// 推不出时 unknown + 0.2，调用方须带 allow_unknown_scope=true。
func InferScope(name, description string) ([]Scope, float64, bool) {
	type hit struct {
		canonical string
		score     float64
	}
	hits := map[string]float64{}
	for _, sys := range knownSystems {
		nameHit := false
		descHit := false
		for _, alias := range sys.aliases {
			if aliasMatches(name, alias) {
				nameHit = true
			}
			if aliasMatches(description, alias) {
				descHit = true
			}
		}
		switch {
		case nameHit && descHit:
			hits[sys.canonical] = 0.9
		case nameHit:
			hits[sys.canonical] = 0.85
		case descHit:
			hits[sys.canonical] = 0.65
		}
	}
	if len(hits) == 0 {
		return []Scope{UnknownScope}, 0.2, true
	}
	// 置信度先对**全部命中**取最高分，再截取前 3 个 scope 输出。
	// 旧实现把 best 的更新放在截断循环里：第 4 个命中若是 name+desc（0.9），
	// 它前面的较低分已经写进 best 并随 break 一起返回，调用方会据此低估
	// 置信度、误走 allow-unknown/人工复核分支。截断只应影响输出条数，不应
	// 影响分数。
	var best float64
	for _, sys := range knownSystems {
		if score, ok := hits[sys.canonical]; ok && score > best {
			best = score
		}
	}
	// 按 registry 顺序稳定输出，避免 map 遍历顺序导致 id 抖动。
	var scopes []Scope
	for _, sys := range knownSystems {
		if _, ok := hits[sys.canonical]; !ok {
			continue
		}
		scopes = append(scopes, Scope{Kind: "system", ID: sys.canonical})
		if len(scopes) == 3 {
			break
		}
	}
	return scopes, best, false
}

// ClassifyKind 由 metadata.type 与正文关键词决定 kind。
// 规则固定（任务契约）：
//   - type=feedback 且正文含 偏好/必须/不要 → preference，否则 fact；
//   - project / reference → fact；
//   - 其它（含 user/缺失）→ fact。
func ClassifyKind(metadataType, body string) string {
	switch strings.ToLower(strings.TrimSpace(metadataType)) {
	case "feedback":
		if containsAny(body, "偏好", "必须", "不要") {
			return "preference"
		}
		return "fact"
	case "project", "reference", "user":
		return "fact"
	default:
		return "fact"
	}
}

func containsAny(s string, needles ...string) bool {
	for _, n := range needles {
		if strings.Contains(s, n) {
			return true
		}
	}
	return false
}

// LayerForKind 偏好/硬约束属于 L0 治理层，其余事实落 L3（§6.1）。
func LayerForKind(kind string) string {
	if kind == "preference" {
		return "L0"
	}
	return "L3"
}

// NormalizeScope 把外部传入的 scope（字符串 / map / 数组）规范成 []Scope。
// 支持：
//   - "system:LogDB"
//   - "LogDB"（默认 kind=system）
//   - {"kind":"repo","id":"x"}
//   - [{"kind":"system","id":"x"}, ...]
//
// known=false 表示没有可识别的作用域（调用方应带 allow_unknown_scope）。
func NormalizeScope(raw any) ([]Scope, bool, error) {
	if raw == nil {
		return nil, false, nil
	}
	switch v := raw.(type) {
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			return nil, false, nil
		}
		kind, id := "system", s
		if parts := strings.SplitN(s, ":", 2); len(parts) == 2 {
			kind, id = strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
		}
		if kind == "" || id == "" {
			return nil, false, nil
		}
		return []Scope{{Kind: kind, ID: id}}, true, nil
	case map[string]any:
		sc, ok := scopeFromMap(v)
		if !ok {
			return nil, false, nil
		}
		return []Scope{sc}, true, nil
	case []any:
		var out []Scope
		for _, item := range v {
			switch t := item.(type) {
			case string:
				scopes, known, err := NormalizeScope(t)
				if err != nil {
					return nil, false, err
				}
				if known {
					out = append(out, scopes...)
				}
			case map[string]any:
				if sc, ok := scopeFromMap(t); ok {
					out = append(out, sc)
				}
			}
		}
		if len(out) == 0 {
			return nil, false, nil
		}
		return out, true, nil
	default:
		return nil, false, nil
	}
}

func scopeFromMap(m map[string]any) (Scope, bool) {
	kind, _ := m["kind"].(string)
	id, _ := m["id"].(string)
	if strings.TrimSpace(kind) == "" || strings.TrimSpace(id) == "" {
		return Scope{}, false
	}
	return Scope{Kind: strings.TrimSpace(kind), ID: strings.TrimSpace(id)}, true
}

// UnknownWriteScope 返回 unknown 作用域与 ok=false，便于统一构造写入。
func UnknownWriteScope() ([]Scope, bool) {
	return []Scope{UnknownScope}, false
}

// ScopeCues 由 scope 生成 cue 列表。
func ScopeCues(scopes []Scope) []Cue {
	cues := make([]Cue, 0, len(scopes))
	for _, sc := range scopes {
		if sc.Kind == "unknown" {
			continue
		}
		cues = append(cues, Cue{Kind: sc.Kind, Value: sc.ID})
	}
	return cues
}
