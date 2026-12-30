package builtin

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/anthropic/claude-go/pkg/tool"
	"github.com/anthropic/claude-go/pkg/types"
)

func TestRegisterPoolToolsWithExtraIndexesDeferredBeforeBuild(t *testing.T) {
	reg := tool.NewRegistry()
	for _, n := range []string{"Bash", "Read", "market_quote", "computer_action"} {
		reg.Register(&fakeTool{name: n})
	}
	extra := []string{"market_quote", "computer_action"}
	pool := RegisterPoolToolsWithExtra(reg, nil, nil, nil, nil, extra)
	pool.SetAlways(CLIDefaultPoolCoreAlways()...)

	if !pool.Advertised("Bash") {
		t.Fatal("core tool Bash should be always advertised")
	}
	if pool.Advertised("market_quote") || pool.Advertised("computer_action") {
		t.Fatal("extra deferred tools must not be advertised before pool_load")
	}
	filtered := pool.FilterAPITools([]types.APITool{{Name: "Bash"}, {Name: "market_quote"}, {Name: "Read"}})
	if len(filtered) != 2 {
		t.Fatalf("FilterAPITools kept %d tools, want 2 (Bash, Read)", len(filtered))
	}

	// pool_search 必须能在刚装配完的索引里搜到额外下沉的工具（验证索引在建表后才建的顺序契约）
	st, ok := reg.Get(PoolSearchName)
	if !ok {
		t.Fatal("pool_search not registered")
	}
	res, err := st.Call(context.Background(), json.RawMessage(`{"query":"market_quote"}`), &tool.ToolContext{})
	if err != nil {
		t.Fatalf("pool_search call: %v", err)
	}
	if res == nil || !strings.Contains(res.Content, "market_quote") {
		t.Fatalf("pool_search must find extra deferred market_quote from index, got %+v", res)
	}

	// pool_load 后下一轮 Advertised 生效
	lt, ok := reg.Get(PoolLoadName)
	if !ok {
		t.Fatal("pool_load not registered")
	}
	lres, err := lt.Call(context.Background(), json.RawMessage(`{"name":"market_quote"}`), &tool.ToolContext{})
	if err != nil || (lres != nil && lres.IsError) {
		t.Fatalf("pool_load failed: res=%+v err=%v", lres, err)
	}
	if !pool.Advertised("market_quote") {
		t.Fatal("market_quote should be advertised after pool_load")
	}
	// computer_action 仍未加载，保持延迟广告
	if pool.Advertised("computer_action") {
		t.Fatal("computer_action should still be deferred")
	}
}

func TestCLIDefaultPoolListsDisjoint(t *testing.T) {
	always := map[string]bool{}
	for _, n := range CLIDefaultPoolCoreAlways() {
		always[n] = true
	}
	for _, n := range CLIDefaultPoolDefaultExtraDeferred() {
		if always[n] {
			t.Fatalf("tool %s appears in both core always and extra deferred lists", n)
		}
	}
}
