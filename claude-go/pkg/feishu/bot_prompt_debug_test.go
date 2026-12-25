package feishu

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/anthropic/claude-go/pkg/api"
)

// bot_prompt_debug_test.go — 只测 applyBotPromptDebug 纯配置同步函数，不启动 Bot / WS / 外部服务。

func TestApplyBotPromptDebugTrueToFalse(t *testing.T) {
	aiClient := &api.Client{PromptDebugEnabled: true, PromptDebugDir: "/tmp/old-prompt-debug"}
	applyBotPromptDebug(aiClient, BotConfig{PromptDebug: false}, t.TempDir())
	if aiClient.PromptDebugEnabled {
		t.Fatal("true→false 后 PromptDebugEnabled 必须为 false（旧逻辑只开不关）")
	}
}

func TestApplyBotPromptDebugFalseToTrueAndDefaults(t *testing.T) {
	stateRoot := t.TempDir()
	aiClient := &api.Client{PromptDebugEnabled: false}
	cfg := BotConfig{
		PromptDebug:           true,
		PromptDebugMaxFiles:   17,
		PromptDebugMaxBytes:   4096,
		PromptDebugSampleRate: 0.25,
		PromptDebugRedact:     true,
	}
	applyBotPromptDebug(aiClient, cfg, stateRoot)
	if !aiClient.PromptDebugEnabled {
		t.Fatal("false→true 后 PromptDebugEnabled 必须为 true")
	}
	if aiClient.PromptDebugDir != filepath.Join(stateRoot, "prompt-debug") {
		t.Fatalf("默认 Dir 应为 <stateRoot>/prompt-debug, got %q", aiClient.PromptDebugDir)
	}
	if aiClient.PromptDebugMaxFiles != 17 || aiClient.PromptDebugMaxBytes != 4096 ||
		aiClient.PromptDebugSampleRate != 0.25 || !aiClient.PromptDebugRedact {
		t.Fatalf("PromptDebug 参数未正确同步: %+v", aiClient)
	}

	// 自定义 Dir 优先；随后再 true→false 也应关闭
	cfg.PromptDebugDir = filepath.Join(stateRoot, "custom-pd")
	applyBotPromptDebug(aiClient, cfg, stateRoot)
	if aiClient.PromptDebugDir != cfg.PromptDebugDir {
		t.Fatalf("自定义 Dir 未生效: %q", aiClient.PromptDebugDir)
	}
	cfg.PromptDebug = false
	applyBotPromptDebug(aiClient, cfg, stateRoot)
	if aiClient.PromptDebugEnabled {
		t.Fatal("再次 true→false 后 PromptDebugEnabled 必须为 false")
	}
}

func TestApplyBotPromptDebugNilClientAndRuntimeJSONConfig(t *testing.T) {
	// nil client 安全不 panic
	applyBotPromptDebug(nil, BotConfig{PromptDebug: true}, t.TempDir())

	// 模拟运行期 config.json engine.promptDebug 从 true 改为 false，经 LoadJSONConfig 同形的 JSON 解析 +
	// DefaultBotConfig + ApplyToBot 快照后能正确得到 false（ApplyEngineSwitches 钩子走的正是这条路径）。
	falseVal := false
	trueVal := true
	jcTrue := &JSONConfig{Engine: &EngineSection{PromptDebug: &trueVal, PromptDebugSampleRate: 0.5}}
	jcFalse := &JSONConfig{Engine: &EngineSection{PromptDebug: &falseVal}}

	bc1 := DefaultBotConfig()
	jcTrue.ApplyToBot(bc1)
	aiClient := &api.Client{}
	stateRoot := t.TempDir()
	applyBotPromptDebug(aiClient, *bc1, stateRoot)
	if !aiClient.PromptDebugEnabled || aiClient.PromptDebugSampleRate != 0.5 {
		t.Fatalf("热配置 true 同步失败: %+v", aiClient)
	}

	bc2 := DefaultBotConfig()
	jcFalse.ApplyToBot(bc2)
	applyBotPromptDebug(aiClient, *bc2, stateRoot)
	if aiClient.PromptDebugEnabled {
		t.Fatal("运行期 JSON promptDebug=false 应把已开启的 aiClient 关掉")
	}

	// 校验 JSON 反序列化本身不会把 false 指针弄丢
	var parsed JSONConfig
	if err := json.Unmarshal([]byte(`{"engine":{"promptDebug":false}}`), &parsed); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if parsed.Engine == nil || parsed.Engine.PromptDebug == nil || *parsed.Engine.PromptDebug {
		t.Fatalf("engine.promptDebug:false 反序列化异常: %+v", parsed.Engine)
	}
}
