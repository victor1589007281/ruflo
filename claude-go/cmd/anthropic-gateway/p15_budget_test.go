package main

import (
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/agent/modelconfig"
	"github.com/anthropic/claude-go/pkg/api"
)

func TestP15GatewayFirstByteDefaultAndBudgetOverride(t *testing.T) {
	if *firstByteTimeout != 60*time.Second || api.DefaultFirstTokenTimeout != 60*time.Second {
		t.Fatalf("网关 -first-byte-timeout 默认应收紧为 60s, got %v", *firstByteTimeout)
	}
	if got := firstByteBudget(modelconfig.ResolvedConfig{}); got != 60*time.Second {
		t.Fatalf("模型未配置时 firstByteBudget 应为默认 60s, got %v", got)
	}
	if got := firstByteBudget(modelconfig.ResolvedConfig{FirstTokenTimeoutSec: 300}); got != 300*time.Second {
		t.Fatalf("显式 firstTokenTimeoutSec=300 (如 Ollama 放宽) 应保留 300s, got %v", got)
	}
	if got := firstByteBudget(modelconfig.ResolvedConfig{FirstTokenTimeoutSec: -1}); got != 0 {
		t.Fatalf("显式 firstTokenTimeoutSec<0 应关闭首字节超时, got %v", got)
	}
}

func TestP15GatewayBuildClientBudgetAndNoAutoFallback(t *testing.T) {
	const remoteBase = "https://opencode-upstream.example.com/v1"

	c := buildClient(modelconfig.ResolvedConfig{
		BaseURL: remoteBase, APIKey: "k", ProviderName: "deepseek-v4.1-flash", Protocol: "anthropic",
	})
	if c.FirstTokenTimeout != 60*time.Second {
		t.Fatalf("buildClient 默认首字节超时应为 60s, got %v", c.FirstTokenTimeout)
	}
	if c.AutoFallbackEnabled {
		t.Fatal("buildClient 默认 AutoFallbackEnabled 必须为 false")
	}

	c2 := buildClient(modelconfig.ResolvedConfig{
		BaseURL: remoteBase, APIKey: "k", ProviderName: "deepseek-v4.1-flash", Protocol: "anthropic",
		FirstTokenTimeoutSec: 120, RetryBudgetSec: 180,
		FallbackModels: []string{"kimi-for-coding"}, // 配置了 FallbackModels 但未开开关
	})
	if c2.FirstTokenTimeout != 120*time.Second || c2.RetryBudget != 180*time.Second {
		t.Fatalf("显式预算未落到 client: ft=%v rb=%v", c2.FirstTokenTimeout, c2.RetryBudget)
	}
	if c2.AutoFallbackEnabled {
		t.Fatal("即便配置了 FallbackModels, 未开 AutoFallbackEnabled 也必须为 false")
	}

	// 本地 Ollama (NewOllamaClient 默认 300s) 不被默认收紧值覆盖。
	ollamaClient := buildClient(modelconfig.ResolvedConfig{
		BaseURL: "http://127.0.0.1:11434/v1", APIKey: "ollama", ProviderName: "lfm", Protocol: "openai",
	})
	if ollamaClient.FirstTokenTimeout != 300*time.Second {
		t.Fatalf("Ollama 显式放宽的 300s 不应被默认 60s 覆盖, got %v", ollamaClient.FirstTokenTimeout)
	}
}
