package search

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestQuotaFileSharesCoolAndEndpoints 钉住 quota.json 两个段互不覆盖。
//
// provider 冷却 (cool) 与 MCP endpoint 退避 (endpoints) 是两条独立写入路径,
// 都落同一份文件。若任一方"读全量→改自己那段→整文件覆盖", 另一方刚写的
// 条目就会被静默抹掉 —— 表现为"刚限流的源/endpoint 下个进程又立刻被打"。
func TestQuotaFileSharesCoolAndEndpoints(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SEARCH_STATE_DIR", dir)

	const endpoint = "https://mcp.example/mcp"
	CoolEndpoint(endpoint, time.Now().Add(time.Hour))

	now := time.Now()
	q := newQuotaTracker()
	q.recordError("p", Wrap("p", ErrRateLimited, errors.New("429")), now)

	// provider 冷却写入之后, endpoint 窗口仍在。
	q2 := newQuotaTracker()
	if q2.available("p", now.Add(time.Second)) {
		t.Fatal("provider 冷却没有落盘")
	}
	if got := EndpointCooldownUntil(endpoint); got.IsZero() {
		t.Fatal("provider 冷却写入把 endpoint 窗口抹掉了")
	}

	// 反向: 再写一个 endpoint 不能把 provider 冷却抹掉。
	CoolEndpoint(endpoint+"-2", time.Now().Add(2*time.Hour))
	q3 := newQuotaTracker()
	if q3.available("p", now.Add(time.Second)) {
		t.Fatal("endpoint 冷却写入把 provider 冷却抹掉了")
	}

	data, err := os.ReadFile(filepath.Join(dir, quotaStateFile))
	if err != nil {
		t.Fatalf("读 quota.json: %v", err)
	}
	var st quotaState
	if err := json.Unmarshal(data, &st); err != nil {
		t.Fatalf("解析 quota.json: %v", err)
	}
	if len(st.Cool) != 1 || len(st.Endpoints) != 2 {
		t.Fatalf("quota.json 两段应同时存在: cool=%v endpoints=%v", st.Cool, st.Endpoints)
	}
}

// TestEndpointCooldownExpiry 验证过期窗口既不会被读回, 也会在下次写入时被 prune。
func TestEndpointCooldownExpiry(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SEARCH_STATE_DIR", dir)

	path := filepath.Join(dir, quotaStateFile)
	past := time.Now().Add(-time.Minute).UnixMilli()
	// 直接写文件绕过 CoolEndpoint 的"过去时间拒写", 模拟上一个进程留下的过期窗口。
	raw, _ := json.Marshal(quotaState{Endpoints: map[string]int64{"old": past}})
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatalf("写 quota.json: %v", err)
	}
	if got := EndpointCooldownUntil("old"); !got.IsZero() {
		t.Fatalf("过期窗口不应返回截止时间: %v", got)
	}

	// 任意一次新写入都会 prune 过期条目。
	CoolEndpoint("fresh", time.Now().Add(time.Hour))
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读 quota.json: %v", err)
	}
	var st quotaState
	if err := json.Unmarshal(data, &st); err != nil {
		t.Fatalf("解析 quota.json: %v", err)
	}
	if _, ok := st.Endpoints["old"]; ok {
		t.Fatalf("过期条目没有被 prune: %v", st.Endpoints)
	}
	if _, ok := st.Endpoints["fresh"]; !ok {
		t.Fatalf("新条目没有写入: %v", st.Endpoints)
	}
}

// TestCoolEndpointRejectsPast 验证过去时间不会写进文件 (否则等于主动制造脏状态)。
func TestCoolEndpointRejectsPast(t *testing.T) {
	t.Setenv("SEARCH_STATE_DIR", t.TempDir())
	CoolEndpoint("past", time.Now().Add(-time.Hour))
	if got := EndpointCooldownUntil("past"); !got.IsZero() {
		t.Fatalf("过去时间不应落盘: %v", got)
	}
}
