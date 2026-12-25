// tool_output.go — 内置工具与 MCP 工具共用的结果序列化契约。
package codeintel

import (
	"encoding/json"
)

// MarshalQueryResultsForTool 序列化 qr.Results 供 MCP / 内置工具出口使用。
//
// 兼容约定：顶层结构保持原样 —— 原本 Results 是对象就输出对象（不再只丢字段或改包壳），
// 原本是数组就输出数组。Native 兜底（native_fallback / native_references）的 isFallback、
// engine、warning 由引擎直接写进 Results 本身，因此只 marshal Results 也不会丢降级标记。
// 若 Results 是数组且 QueryType 为 native 兜底，则给数组元素补齐 engine/isFallback 字段，
// 让旧出口即使只序列化 qr.Results 也能看到降级标记。
func MarshalQueryResultsForTool(qr *QueryResult) string {
	if qr == nil {
		return "null"
	}
	out := qr.Results
	switch qr.QueryType {
	case "native_fallback", "native_references":
		if m, ok := out.(map[string]interface{}); ok {
			cp := copyStringMap(m)
			if _, ok := cp["isFallback"]; !ok {
				cp["isFallback"] = true
			}
			if _, ok := cp["engine"]; !ok {
				cp["engine"] = qr.QueryType
			}
			if _, ok := cp["warning"]; !ok {
				cp["warning"] = nativeFallbackWarning
			}
			out = cp
		} else if list, ok := out.([]interface{}); ok {
			patched := make([]interface{}, len(list))
			for i, item := range list {
				if im, ok := item.(map[string]interface{}); ok {
					cp := copyStringMap(im)
					if _, ok := cp["isFallback"]; !ok {
						cp["isFallback"] = true
					}
					if _, ok := cp["engine"]; !ok {
						cp["engine"] = qr.QueryType
					}
					patched[i] = cp
				} else {
					patched[i] = item
				}
			}
			out = patched
		}
	}
	raw, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return `{"error":"failed to marshal query results"}`
	}
	return string(raw)
}

// 共用参数说明片段（MCP 工具 schema 与内置工具补丁保持一致）。
const (
	queryParamTargetDesc   = "For query_type=impact: target symbol name to analyze (e.g. buildEngine). Recommended parameter; do NOT pass only a file path. Priority: target > file_path. Legacy file_path is accepted as an alias."
	queryParamFilePathDesc = "Optional disambiguation file path for navigate/find_refs (picks the same-named symbol in that file; NOT a file outline). For impact, legacy alias of target (prefer passing a symbol name in target)."
	queryParamSymbolDesc   = "Symbol name for navigate / find_refs / cross_shard / query / explain (for semantic, natural-language query text; path uses symbol as source and target_symbol as destination). For impact, prefer target."
	queryParamDepthDesc    = "Traversal depth: impact passes --depth <n> to gitnexus impact when depth > 0 (CLI default 3 when omitted)."
	queryParamShardDesc    = "Shard / scope filter. For god_nodes: source-file path prefix or directory (e.g. claude-go/pkg) or a language keyword (go, ts, py); filters before taking top_n."
	queryParamLanguageDesc = "Optional language filter for god_nodes (go, ts, js, py, rs); intersects with shard."
)
