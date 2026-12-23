package sessionapi

import (
	"os"
	"strings"
)

// MapCwdForWebapp 把调用方（如 k8s 容器内）的 cwd 前缀映射为 webapp 所在宿主可见的路径。
//
// 背景：claude-go 跑在 k8s Pod 里时 --cwd 常是容器路径 /workspace，而 webapp 会话服务
// 在宿主机上执行并校验 cwd 必须真实存在；同一块存储在宿主上另有挂载路径（如
// /mnt/data/claude-go/workspace），直接透传会被 webapp 以 cwd_not_found 拒绝。
//
// 通过 CLAUDE_AGENT_WEBAPP_CWD_MAP 配置映射表，多条目用分号或逗号分隔，单条形如
// "from=to"（例如 "/workspace=/mnt/data/claude-go/workspace"）。匹配最长前缀优先，
// 未命中或配置为空时原样返回（保持单进程/同路径部署零配置不变）。
func MapCwdForWebapp(cwd string) string {
	return mapCwdWithRule(strings.TrimSpace(cwd), os.Getenv("CLAUDE_AGENT_WEBAPP_CWD_MAP"))
}

type cwdMapRule struct {
	from string
	to   string
}

func mapCwdWithRule(cwd, rawRules string) string {
	if cwd == "" || strings.TrimSpace(rawRules) == "" {
		return cwd
	}
	rules := parseCwdMapRules(rawRules)
	// 最长 from 前缀优先，避免短前缀先截走更具体的映射。
	for i := 0; i < len(rules); i++ {
		for j := i + 1; j < len(rules); j++ {
			if len(rules[j].from) > len(rules[i].from) {
				rules[i], rules[j] = rules[j], rules[i]
			}
		}
	}
	for _, r := range rules {
		if cwd == r.from {
			return r.to
		}
		prefix := r.from
		if prefix != "/" {
			prefix += "/"
		} else {
			prefix = "/"
		}
		if strings.HasPrefix(cwd, prefix) {
			rest := strings.TrimPrefix(cwd, prefix)
			if r.to == "/" {
				return "/" + rest
			}
			return strings.TrimRight(r.to, "/") + "/" + rest
		}
	}
	return cwd
}

func parseCwdMapRules(raw string) []cwdMapRule {
	fields := strings.FieldsFunc(raw, func(r rune) bool { return r == ';' || r == ',' || r == '\n' })
	var out []cwdMapRule
	for _, f := range fields {
		k, v, ok := strings.Cut(strings.TrimSpace(f), "=")
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if !ok || k == "" || v == "" {
			continue
		}
		if k != "/" {
			k = strings.TrimRight(k, "/")
		}
		out = append(out, cwdMapRule{from: k, to: v})
	}
	return out
}
