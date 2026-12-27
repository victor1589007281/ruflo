// readcache.go —— Dynamic Workflow 运行级共享只读查询缓存与重复命令检测。
//
// 同一个 workflow run 的多个子代理经常重复读取同一文件/同一 codeintel 查询。
// 该缓存以 (toolName, 规范化入参, cwd) 为键复用成功的只读结果，避免同 wave 与
// 跨 wave 重复打满上下文。缓存只覆盖白名单内的确定性只读工具；Bash 不做结果缓存
// (可能有未知副作用)，只做重复命令检测。任何疑似写入都会整体失效缓存，读文件
// 另带 stat 指纹校验，外部改动同样会触发未命中。
package tool

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/anthropic/claude-go/pkg/types"
)

const (
	readCacheMaxEntries = 1024
	readCacheMaxBytes   = 64 << 20
)

// ToolReadCache 是一次 workflow run 内共享的只读结果缓存。零值不可用，用
// NewToolReadCache 创建。所有方法并发安全。
type ToolReadCache struct {
	mu       sync.Mutex
	entries  map[string]*readCacheEntry
	order    []cacheOrder
	seq      uint64
	bytes    int
	bashSeen map[string]int

	hits          int
	misses        int
	stores        int
	invalidations int
	savedBytes    int
	bashCalls     int
	uniqueBash    int
	dupBash       int
}

type cacheOrder struct {
	key string
	seq uint64
}

type readCacheEntry struct {
	seq     uint64
	tool    string
	result  ToolResult
	bytes   int
	path    string
	size    int64
	modNano int64
}

// ReadCacheStats 是只读缓存的观测快照 (写入 run.json 与面板)。
type ReadCacheStats struct {
	Hits          int     `json:"hits"`
	Misses        int     `json:"misses"`
	Stores        int     `json:"stores"`
	Invalidations int     `json:"invalidations"`
	SavedBytes    int     `json:"savedBytes"`
	BashCalls     int     `json:"bashCalls"`
	UniqueBash    int     `json:"uniqueBashCommands"`
	DuplicateBash int     `json:"duplicateBashCommands"`
	Entries       int     `json:"entries"`
	EntryBytes    int     `json:"entryBytes"`
	HitRate       float64 `json:"hitRate"`
}

// NewToolReadCache 创建一个空的共享只读缓存。
func NewToolReadCache() *ToolReadCache {
	return &ToolReadCache{
		entries:  make(map[string]*readCacheEntry),
		bashSeen: make(map[string]int),
	}
}

// cacheableReadTool 判定工具是否进入结果缓存白名单。刻意只收确定性只读工具:
// Bash/WebFetch/MCP 等有副作用或强时效性的调用不进缓存。
func cacheableReadTool(name string) bool {
	switch name {
	case "Read", "FileRead", "Grep", "Glob", "LS", "ListDir",
		"code_intel_query", "code_intel_status", "ToolSearch":
		return true
	}
	return false
}

func cacheKey(toolName string, input json.RawMessage, cwd string) string {
	canon := canonicalInput(input)
	absCwd := strings.TrimSpace(cwd)
	if absCwd != "" {
		if a, err := filepath.Abs(absCwd); err == nil {
			absCwd = a
		}
	}
	h := sha256.New()
	h.Write([]byte(toolName))
	h.Write([]byte{0})
	h.Write([]byte(canon))
	h.Write([]byte{0})
	h.Write([]byte(absCwd))
	return hex.EncodeToString(h.Sum(nil))
}

func canonicalInput(input json.RawMessage) string {
	trimmed := strings.TrimSpace(string(input))
	if trimmed == "" {
		return "{}"
	}
	var v any
	if err := json.Unmarshal(input, &v); err != nil {
		return trimmed
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return trimmed
	}
	return string(raw)
}

func readFingerprint(toolName string, input json.RawMessage, cwd string) (string, int64, int64, bool) {
	if toolName != "Read" && toolName != "FileRead" {
		return "", 0, 0, false
	}
	p := toolInputPath(input)
	if p == "" {
		return "", 0, 0, false
	}
	if !filepath.IsAbs(p) && strings.TrimSpace(cwd) != "" {
		p = filepath.Join(cwd, p)
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", 0, 0, false
	}
	st, err := os.Stat(abs)
	if err != nil {
		return "", 0, 0, false
	}
	return abs, st.Size(), st.ModTime().UnixNano(), true
}

func cloneToolResult(r ToolResult) ToolResult {
	out := r
	if len(r.Images) > 0 {
		out.Images = append([]types.MediaSource(nil), r.Images...)
	}
	if r.Receipt != nil {
		rc := *r.Receipt
		out.Receipt = &rc
	}
	return out
}

// Lookup 查询缓存。仅白名单工具会被查询；未命中计一次 miss 并返回 false。
func (c *ToolReadCache) Lookup(toolName string, input json.RawMessage, cwd string) (*ToolResult, bool) {
	if c == nil || !cacheableReadTool(toolName) {
		return nil, false
	}
	key := cacheKey(toolName, input, cwd)
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok {
		c.misses++
		return nil, false
	}
	if e.path != "" {
		st, err := os.Stat(e.path)
		if err != nil || st.Size() != e.size || st.ModTime().UnixNano() != e.modNano {
			c.removeLocked(key)
			c.misses++
			return nil, false
		}
	}
	c.hits++
	c.savedBytes += e.bytes
	res := cloneToolResult(e.result)
	return &res, true
}

// AfterCall 在工具真正执行后记录缓存/失效/重复命令。返回非空字符串时表示应在
// 结果尾部附加的观察提示 (目前仅重复 Bash 命令)。
func (c *ToolReadCache) AfterCall(toolName string, input json.RawMessage, cwd string, isReadOnly bool, res *ToolResult) string {
	if c == nil {
		return ""
	}
	if toolName == "Bash" {
		return c.afterBash(input, cwd, res)
	}
	if cacheableReadTool(toolName) {
		if res == nil || res.IsError {
			return ""
		}
		c.store(toolName, input, cwd, res)
		return ""
	}
	if !isReadOnly {
		c.invalidateAll(true)
	}
	return ""
}

func (c *ToolReadCache) afterBash(input json.RawMessage, cwd string, res *ToolResult) string {
	cmd := readCacheBashCommand(input)
	trimmed := strings.TrimSpace(cmd)
	keyCwd := strings.TrimSpace(cwd)
	if keyCwd != "" {
		if a, err := filepath.Abs(keyCwd); err == nil {
			keyCwd = a
		}
	}
	key := keyCwd + "\x00" + strings.Join(strings.Fields(trimmed), " ")
	c.mu.Lock()
	c.bashCalls++
	count := c.bashSeen[key]
	if count == 0 {
		c.uniqueBash++
	}
	count++
	c.bashSeen[key] = count
	duplicate := count > 1
	if duplicate {
		c.dupBash++
	}
	c.mu.Unlock()

	if !isReadOnlyBashCommand(trimmed) {
		c.invalidateAll(true)
	}
	if duplicate && (res == nil || !res.IsError) {
		return "[duplicate-command] 该 Bash 命令在本 workflow 中已执行第 " + strconv.Itoa(count) +
			" 次；请复用前一次结果，避免重复执行相同查询。"
	}
	return ""
}

func (c *ToolReadCache) store(toolName string, input json.RawMessage, cwd string, res *ToolResult) {
	key := cacheKey(toolName, input, cwd)
	path, size, modNano, hasFP := readFingerprint(toolName, input, cwd)
	entry := &readCacheEntry{
		tool:    toolName,
		result:  cloneToolResult(*res),
		bytes:   len(res.Content),
		path:    path,
		size:    size,
		modNano: modNano,
	}
	if !hasFP {
		entry.path = ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seq++
	entry.seq = c.seq
	if old, ok := c.entries[key]; ok {
		c.bytes -= old.bytes
	}
	c.entries[key] = entry
	c.bytes += entry.bytes
	c.order = append(c.order, cacheOrder{key: key, seq: entry.seq})
	c.stores++
	c.evictLocked()
}

func (c *ToolReadCache) removeLocked(key string) {
	if e, ok := c.entries[key]; ok {
		c.bytes -= e.bytes
		delete(c.entries, key)
	}
}

func (c *ToolReadCache) evictLocked() {
	for len(c.entries) > readCacheMaxEntries || c.bytes > readCacheMaxBytes {
		if len(c.order) == 0 {
			break
		}
		head := c.order[0]
		c.order = c.order[1:]
		e, ok := c.entries[head.key]
		if !ok || e.seq != head.seq {
			continue
		}
		c.bytes -= e.bytes
		delete(c.entries, head.key)
	}
}

func (c *ToolReadCache) invalidateAll(count bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) == 0 {
		return
	}
	c.entries = make(map[string]*readCacheEntry)
	c.order = nil
	c.bytes = 0
	if count {
		c.invalidations++
	}
}

// InvalidateAll 显式清空所有缓存条目。
func (c *ToolReadCache) InvalidateAll() {
	if c == nil {
		return
	}
	c.invalidateAll(true)
}

// Stats 返回只读缓存的观测快照。
func (c *ToolReadCache) Stats() ReadCacheStats {
	if c == nil {
		return ReadCacheStats{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	st := ReadCacheStats{
		Hits:          c.hits,
		Misses:        c.misses,
		Stores:        c.stores,
		Invalidations: c.invalidations,
		SavedBytes:    c.savedBytes,
		BashCalls:     c.bashCalls,
		UniqueBash:    c.uniqueBash,
		DuplicateBash: c.dupBash,
		Entries:       len(c.entries),
		EntryBytes:    c.bytes,
	}
	if total := st.Hits + st.Misses; total > 0 {
		st.HitRate = float64(st.Hits) / float64(total)
	}
	return st
}

// isReadOnlyBashCommand 保守判定 Bash 命令是否明显只读。只有明显只读的命令才
// 不触发缓存整体失效；任何不确定写法都按可能写入处理。
func isReadOnlyBashCommand(cmd string) bool {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return false
	}
	// 命令替换/重定向/后台/多语句都按可能写入处理。
	if strings.ContainsAny(cmd, "`") || strings.Contains(cmd, "$(") ||
		strings.Contains(cmd, ">") || strings.Contains(cmd, "<") ||
		strings.Contains(cmd, "&&") || strings.Contains(cmd, "||") ||
		strings.ContainsAny(cmd, ";\n\r&") {
		return false
	}
	parts := strings.Split(cmd, "|")
	for _, part := range parts {
		fields := strings.Fields(strings.TrimSpace(part))
		if len(fields) == 0 {
			return false
		}
		// 跳过前置 env 赋值 (FOO=bar cmd) 时按不确定处理。
		if strings.Contains(fields[0], "=") {
			return false
		}
		base := filepath.Base(fields[0])
		for _, f := range fields[1:] {
			if f == "-i" || strings.HasPrefix(f, "--in-place") || f == "-delete" ||
				f == "-exec" || f == "-execdir" || f == "-ok" {
				return false
			}
		}
		switch base {
		case "rg", "grep", "egrep", "fgrep", "sed", "nl", "head", "tail", "wc",
			"ls", "find", "cat", "awk", "pwd", "echo", "stat", "file", "du", "jq",
			"sort", "uniq", "cut", "tr", "comm", "tree", "which", "basename", "dirname":
		case "git":
			if len(fields) < 2 {
				return false
			}
			switch fields[1] {
			case "status", "log", "diff", "show", "rev-parse", "ls-files", "grep", "blame", "shortlog":
			default:
				return false
			}
		default:
			return false
		}
	}
	return true
}

// readCacheBashCommand 从 Bash 入参解析 command 字段。
func readCacheBashCommand(input json.RawMessage) string {
	if len(input) == 0 {
		return ""
	}
	var m map[string]any
	if json.Unmarshal(input, &m) != nil {
		return ""
	}
	if v, ok := m["command"].(string); ok {
		return v
	}
	return ""
}
