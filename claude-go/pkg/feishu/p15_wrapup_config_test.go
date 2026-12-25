package feishu

// P1-5 近限收口真实 RC 链路验证 + 预算/默认不切模型配置映射测试。
// 上游全部为本地 httptest.NewServer, 不访问任何外部模型 API。

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/agent/modelconfig"
)

// 1. 真实链路: sm.config / engine.Config → ReserveAndRunStream → queryLoop 近限收口。
func TestP15FeishuNearLimitWrapUpInReserveAndRunStream(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		var req struct {
			Tools []json.RawMessage `json:"tools"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		// 收口阶段: 末轮工具面被撤掉 (len(Tools)==0) 时产出完整报告。
		if len(req.Tools) == 0 {
			rcWriteSSEText(w, []string{"# 行业研究报告\n核心结论与证据已完成交付。"}, "end_turn")
			return
		}
		writeSSEToolUse(w, t, "Read", `{"file_path":"/nonexistent-p15-wrapup-file"}`)
	}))
	defer srv.Close()

	sm := rcNewTestSM(t, srv.URL)

	// 1a. 默认开启: MaxTurns=12 (>=8), 模型一直调工具也能在预算内以 completed 交付报告。
	id := "p15_wrapup_default_on"
	sess := sm.GetOrCreate(id)
	if sess == nil || sess.Engine == nil || sess.Engine.Config == nil {
		t.Fatal("session/engine 未正确初始化")
	}
	sess.Engine.Config.MaxTurns = 12
	reply, _, err := sm.ReserveAndRunStream(context.Background(), id, nil, "做一份行业调研", nil)
	if err != nil {
		t.Fatalf("近限收口应正常完成而非报 max_turns_exhausted: err=%v reply=%q", err, reply)
	}
	if !strings.Contains(reply, "行业研究报告") || !strings.Contains(reply, "核心结论") {
		t.Fatalf("应交付完整报告正文, got %q", reply)
	}
	if term := sess.Engine.LastTerminal(); term.Reason != "completed" {
		t.Fatalf("LastTerminal().Reason = %q, want completed", term.Reason)
	}

	// 1b. 通过 BotConfig (sm.config) 关闭近限收口 → 新建会话继承开关, 同样上游返回 max_turns_exhausted。
	if sm.config == nil {
		t.Fatal("sm.config 不应为 nil")
	}
	oldDisable := sm.config.DisableNearLimitWrapUp
	sm.config.DisableNearLimitWrapUp = true
	defer func() { sm.config.DisableNearLimitWrapUp = oldDisable }()

	idOff := "p15_wrapup_disabled"
	sessOff := sm.GetOrCreate(idOff)
	if sessOff == nil || sessOff.Engine == nil || sessOff.Engine.Config == nil {
		t.Fatal("off session 未正确初始化")
	}
	if !sessOff.Engine.Config.DisableNearLimitWrapUp {
		t.Fatal("BotConfig.DisableNearLimitWrapUp 未透传到 session engine.Config")
	}
	sessOff.Engine.Config.MaxTurns = 12
	_, _, errOff := sm.ReserveAndRunStream(context.Background(), idOff, nil, "做一份行业调研", nil)
	if errOff == nil || !strings.Contains(errOff.Error(), "max_turns_exhausted") {
		t.Fatalf("关闭收口后超限应报 max_turns_exhausted, got %v", errOff)
	}
	if term := sessOff.Engine.LastTerminal(); term.Reason != "max_turns" {
		t.Fatalf("关闭收口后 LastTerminal().Reason = %q, want max_turns", term.Reason)
	}
}

// 2. JSONConfig → BotConfig 近限收口配置映射与开关语义。
func TestP15FeishuWrapUpConfigMappingFromJSON(t *testing.T) {
	enabled := false
	jc := JSONConfig{
		AI: &AISection{FallbackAliases: []string{"kimi:kimi-for-coding"}},
		Engine: &EngineSection{
			NearLimitWrapUpEnabled: &enabled,
			NearLimitWrapUpTurns:   3,
			NearLimitWrapUpWallSec: 120,
		},
	}
	var bc BotConfig
	jc.ApplyToBot(&bc)
	if !bc.DisableNearLimitWrapUp || bc.NearLimitWrapUpTurns != 3 || bc.NearLimitWrapUpWallSec != 120 {
		t.Fatalf("EngineSection 近限收口配置映射错误: %+v", bc)
	}
	if bc.AutoFallbackEnabled {
		t.Fatal("ai.autoFallbackEnabled 默认必须为 false")
	}

	enabled = true
	jc.ApplyToBot(&bc)
	if bc.DisableNearLimitWrapUp {
		t.Fatal("nearLimitWrapUpEnabled=true 时 DisableNearLimitWrapUp 应为 false")
	}
}

// 3. clientForAlias 全链路: FallbackAliases 非空也不自动切模型; 预算配置落到 api.Client。
func TestP15FeishuClientForAliasBudgetAndNoAutoFallback(t *testing.T) {
	// 避免宿主环境 CLAUDE_GO_LLM_GATEWAY 覆盖 provider BaseURL (测试只用本地 httptest 地址, 不发请求)。
	t.Setenv("CLAUDE_GO_LLM_GATEWAY", "")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("配置解析测试不应发起任何上游请求")
	}))
	defer srv.Close()

	bc := BotConfig{
		ModelAlias:      "opencode:deepseek-v4.1-flash",
		FallbackAliases: []string{"kimi:kimi-for-coding"}, // 复刻线上配置形态
		// AutoFallbackEnabled 默认 false
		Providers: ProvidersSection{
			"opencode": {
				Name: "opencode", BaseURL: srv.URL, APIKey: "k1",
				Models: map[string]ProviderModelConfig{
					"opencode:deepseek-v4.1-flash": {
						FirstTokenTimeoutSec: 45, RetryBudgetSec: 90,
					},
					"opencode:explicit-disable-fb": {
						FirstTokenTimeoutSec: -1, RetryBudgetSec: 0,
						AutoFallbackEnabled: true, // 模型级显式 true
					},
				},
			},
			"kimi": {
				Name: "kimi", BaseURL: srv.URL, APIKey: "k2",
				Models: map[string]ProviderModelConfig{
					"kimi:kimi-for-coding": {RetryBudgetSec: -1, FirstTokenTimeoutSec: 300},
				},
			},
		},
	}

	mj := buildModelConfigJSON(&bc)
	reg := modelconfig.NewProviderRegistry()
	for _, p := range mj.Providers {
		reg.RegisterProvider(p)
	}
	resolver := modelconfig.NewConfigResolver(reg, mj.AI.GlobalConfig, mj.AI.Plans)
	sm := &SessionManager{}
	sm.SetModelResolver(resolver)

	rc := resolver.Resolve("", "") // 走 plan/role 主解析 (含 DefaultFallbackAliases 解析)
	if len(rc.FallbackModels) == 0 {
		t.Fatalf("前置检查: FallbackModels 列表应已被解析出来, got %+v", rc)
	}
	if rc.AutoFallbackEnabled {
		t.Fatal("尽管配置了 FallbackAliases, AutoFallbackEnabled 也必须默认为 false")
	}

	cli := sm.clientForAlias("opencode:deepseek-v4.1-flash")
	if cli == nil {
		t.Fatal("clientForAlias 返回 nil")
	}
	if cli.Model != "deepseek-v4.1-flash" {
		t.Fatalf("模型不得被切换: Model = %q, want deepseek-v4.1-flash", cli.Model)
	}
	if cli.AutoFallbackEnabled {
		t.Fatal("clientForAlias 默认 AutoFallbackEnabled 必须为 false")
	}
	if cli.FirstTokenTimeout != 45*time.Second || cli.RetryBudget != 90*time.Second {
		t.Fatalf("预算字段未落到 client: FirstTokenTimeout=%v RetryBudget=%v", cli.FirstTokenTimeout, cli.RetryBudget)
	}

	// 模型级显式覆盖: firstTokenTimeoutSec=-1 (关闭) 与 autoFallbackEnabled=true。
	cliOverride := sm.clientForAlias("opencode:explicit-disable-fb")
	if cliOverride == nil || cliOverride.FirstTokenTimeout != -time.Second || !cliOverride.AutoFallbackEnabled {
		t.Fatalf("模型级显式预算/回退开关覆盖未生效: %+v", cliOverride)
	}

	// 全局 autoFallbackEnabled=true 时才允许开启。
	bc.AutoFallbackEnabled = true
	mjOn := buildModelConfigJSON(&bc)
	regOn := modelconfig.NewProviderRegistry()
	for _, p := range mjOn.Providers {
		regOn.RegisterProvider(p)
	}
	resolverOn := modelconfig.NewConfigResolver(regOn, mjOn.AI.GlobalConfig, mjOn.AI.Plans)
	sm.SetModelResolver(resolverOn)
	cliOn := sm.clientForAlias("opencode:deepseek-v4.1-flash")
	if cliOn == nil || !cliOn.AutoFallbackEnabled {
		t.Fatal("全局显式 autoFallbackEnabled=true 时 clientForAlias 应开启 AutoFallbackEnabled")
	}
}
