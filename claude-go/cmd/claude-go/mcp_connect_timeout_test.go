package main

// MCP 握手预算的测试。为什么值得单独测：connectMCP 的调用方传 context.Background()，
// 没有预算的话一个哑掉的 server 会把 buildEngine 永久挂住（实测过一次：npx 拉包卡死,
// run 三分钟一条输出都没有, 看着像 claude-go 自己死了）。这些用例锁住"可选依赖坏掉
// 只降级、不连坐"这条不变量。

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/mcp"
)

func TestMCPConnectTimeoutParsing(t *testing.T) {
	cases := []struct {
		env  string
		want time.Duration
	}{
		{"", defaultMCPConnectTimeout},
		{"45s", 45 * time.Second},
		{"500ms", 500 * time.Millisecond},
		{"0", 0},        // 显式关掉超时
		{"-1s", -time.Second},
		{"不是时长", defaultMCPConnectTimeout}, // 解析失败退回默认
	}
	for _, c := range cases {
		t.Setenv("CLAUDE_GO_MCP_CONNECT_TIMEOUT", c.env)
		if got := mcpConnectTimeout(); got != c.want {
			t.Fatalf("env=%q: got %v, want %v", c.env, got, c.want)
		}
	}
}

// 一个永远不回 initialize 的 server（这里是 sleep）必须在预算内被放弃,
// 且错误文案点明"握手超时"与放宽办法。
func TestConnectMCPOneTimesOutOnSilentServer(t *testing.T) {
	cfg := mcp.ServerConfig{Name: "silent", Command: "sleep", Args: []string{"30"}, Transport: "stdio"}
	started := time.Now()
	conn, err := connectMCPOne(context.Background(), mcp.NewClient(), cfg, 300*time.Millisecond)
	elapsed := time.Since(started)
	if err == nil {
		if conn != nil {
			_ = conn.Close()
		}
		t.Fatal("静默 server 不应连接成功")
	}
	if !strings.Contains(err.Error(), "握手超时") {
		t.Fatalf("错误文案要说明是握手超时, got: %v", err)
	}
	if !strings.Contains(err.Error(), "CLAUDE_GO_MCP_CONNECT_TIMEOUT") {
		t.Fatalf("错误文案要给出放宽办法, got: %v", err)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("预算没生效: 耗时 %s", elapsed)
	}
}

// budget<=0 走不限时分支（不改行为, 只验证不会立刻误判超时）。
// 用一个真实存在的握手应答者代价太高, 这里只验证空命令路径不被预算逻辑干扰。
func TestConnectMCPEmptyPathIsNotAnError(t *testing.T) {
	conns, err := connectMCP(context.Background(), "")
	if err != nil || conns != nil {
		t.Fatalf("空路径 = 没配 MCP, 应返回 (nil, nil), got (%v, %v)", conns, err)
	}
}

// ★ 回归用例：握手成功之后子进程必须还活着。
//
// 这不是"锦上添花"——2026-11-28 的握手预算用 exec.CommandContext 起子进程，
// connectMCPOne 的 defer cancel() 一执行就把 server SIGKILL 了，所有 stdio MCP
// 工具从此只会回 `write |1: broken pipe`，而失败文案指向"桥坏了"，没人会想到
// 是客户端自己杀的。只有"成功路径上进程仍存活"能锁住这条不变量。
func TestConnectMCPOneKeepsServerAliveAfterHandshake(t *testing.T) {
	cfg := mcp.ServerConfig{
		Name:      "alive",
		Command:   os.Args[0],
		Args:      []string{"-test.run=TestMCPHelperProcess"},
		Transport: "stdio",
		Env:       map[string]string{"GO_WANT_MCP_HELPER": "1"},
	}
	conn, err := connectMCPOne(context.Background(), mcp.NewClient(), cfg, 5*time.Second)
	if err != nil {
		t.Fatalf("握手应答者不应连接失败: %v", err)
	}
	defer conn.Close()
	if conn.Process == nil || conn.Process.Process == nil {
		t.Fatal("连接成功但没有子进程句柄")
	}
	// 给 CommandContext 的看门狗足够时间动手（它在 ctx 取消后几乎立刻 kill）。
	time.Sleep(300 * time.Millisecond)
	if err := conn.Process.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("握手成功后 server 被杀了（这正是 broken pipe 的根因）: %v", err)
	}
}

// TestMCPHelperProcess 充当 stdio MCP server：应答 initialize / tools/list。
// 用测试二进制自己当 server，避免依赖 node/python 之类的额外运行时。
func TestMCPHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_MCP_HELPER") != "1" {
		return
	}
	enc := json.NewEncoder(os.Stdout)
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		var req struct {
			ID     *int   `json:"id"`
			Method string `json:"method"`
		}
		if err := json.Unmarshal(sc.Bytes(), &req); err != nil || req.ID == nil {
			continue // 通知（无 id）不需要应答
		}
		var result interface{}
		switch req.Method {
		case "initialize":
			result = map[string]interface{}{
				"protocolVersion": "2024-11-05",
				"capabilities":    map[string]interface{}{"tools": map[string]interface{}{}},
				"serverInfo":      map[string]interface{}{"name": "helper", "version": "0"},
			}
		case "tools/list":
			result = map[string]interface{}{"tools": []interface{}{}}
		default:
			continue
		}
		_ = enc.Encode(map[string]interface{}{"jsonrpc": "2.0", "id": *req.ID, "result": result})
	}
	os.Exit(0)
}
