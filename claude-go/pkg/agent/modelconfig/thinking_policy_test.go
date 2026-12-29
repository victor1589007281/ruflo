package modelconfig

import (
	"encoding/json"
	"testing"

	"github.com/anthropic/claude-go/pkg/thinkingpolicy"
)

func TestModelConfigThinkingPolicyJSON(t *testing.T) {
	raw := `{
	  "providers": {
	    "opencode": {
	      "name": "opencode",
	      "baseUrl": "https://opencode.example.com/v1",
	      "apiKey": "sk-test",
	      "models": {
	        "opencode:deepseek-v4.1-flash": {
	          "maxTokens": 65536,
	          "thinkingPolicy": {
	            "normalizeEffort": true,
	            "effortCeiling": "high",
	            "effortMap": {"xhigh": "high", "max": "high"},
	            "defaultThinking": {"type": "enabled", "budget_tokens": 4096},
	            "defaultEffort": "low",
	            "budgetEffort": true,
	            "openaiThinking": "reasoning_effort",
	            "thresholds": {"thinkCharsWarn": 12000, "thinkRatioWarn": 0.8}
	          }
	        }
	      }
	    }
	  }
	}`
	var cfg ConfigJSON
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatalf("unmarshal ConfigJSON failed: %v", err)
	}
	mc, ok := cfg.Providers["opencode"].Models["opencode:deepseek-v4.1-flash"]
	if !ok {
		t.Fatal("model not found after unmarshal")
	}
	tp := mc.ThinkingPolicy
	if tp == nil {
		t.Fatal("ThinkingPolicy is nil after unmarshal")
	}
	if !tp.NormalizeEffort || tp.EffortCeiling != "high" || tp.DefaultEffort != "low" ||
		!tp.BudgetEffort || tp.OpenAIThinking != "reasoning_effort" {
		t.Fatalf("unexpected ThinkingPolicy: %+v", tp)
	}
	if tp.EffortMap["xhigh"] != "high" || tp.DefaultThinking["budget_tokens"] != float64(4096) {
		t.Fatalf("map fields lost: %+v", tp)
	}
	if tp.Thresholds == nil || tp.Thresholds.ThinkCharsWarn != 12000 || tp.ResolvedThresholds().ThinkRatioWarn != 0.8 {
		t.Fatalf("thresholds lost: %+v", tp.Thresholds)
	}

	// 未配置 thinkingPolicy 的模型反序列化后保持 nil。
	var bare ModelConfig
	if err := json.Unmarshal([]byte(`{"maxTokens": 1024}`), &bare); err != nil {
		t.Fatalf("unmarshal bare ModelConfig failed: %v", err)
	}
	if bare.ThinkingPolicy != nil {
		t.Fatalf("bare model should have nil ThinkingPolicy, got %+v", bare.ThinkingPolicy)
	}
}

func TestThinkingPolicyAliasInheritanceAndIsolation(t *testing.T) {
	r := NewProviderRegistry()
	r.RegisterProvider(ProviderConfig{
		Name:    "opencode",
		BaseURL: "https://opencode.example.com/v1",
		APIKey:  "sk-oc",
		Models: map[string]ModelConfig{
			"opencode:base-model": {
				ThinkingPolicy: &thinkingpolicy.Config{
					NormalizeEffort: true,
					EffortCeiling:   "high",
					EffortMap:       map[string]string{"xhigh": "high"},
					DefaultEffort:   "low",
					Thresholds:      &thinkingpolicy.Thresholds{ThinkCharsWarn: 12000},
				},
			},
			"opencode:child-model": {
				AliasOf: "opencode:base-model",
				ThinkingPolicy: &thinkingpolicy.Config{
					EffortCeiling: "medium",
					EffortMap:     map[string]string{"max": "low"},
				},
			},
			"opencode:plain-model": {
				MaxTokens: 4096,
			},
		},
	})
	resolver := NewConfigResolver(r, GlobalConfig{DefaultModelAlias: "opencode:child-model"}, nil)

	// 1. LookupModelParams 与 Resolve 均拿到合并结果。
	params := r.LookupModelParams("opencode:child-model")
	if params == nil || params.ThinkingPolicy == nil {
		t.Fatal("LookupModelParams missing ThinkingPolicy on alias")
	}
	assertMergedThinkingPolicy(t, params.ThinkingPolicy)

	for _, rc := range []ResolvedConfig{
		resolver.Resolve("", ""),
		resolver.ResolveAlias("opencode:child-model"),
		resolver.ResolveRegisteredAlias("opencode:child-model"),
	} {
		assertMergedThinkingPolicy(t, rc.ThinkingPolicy)
	}

	// 2. 父模型自身不被子模型覆盖污染。
	baseParams := r.LookupModelParams("opencode:base-model")
	if baseParams == nil || baseParams.ThinkingPolicy == nil {
		t.Fatal("base model missing ThinkingPolicy")
	}
	if baseParams.ThinkingPolicy.EffortCeiling != "high" {
		t.Fatalf("base EffortCeiling mutated by alias: %q", baseParams.ThinkingPolicy.EffortCeiling)
	}
	if _, ok := baseParams.ThinkingPolicy.EffortMap["max"]; ok {
		t.Fatalf("base EffortMap mutated by alias: %v", baseParams.ThinkingPolicy.EffortMap)
	}
	baseRC := resolver.ResolveAlias("opencode:base-model")
	if baseRC.ThinkingPolicy == nil || baseRC.ThinkingPolicy.EffortCeiling != "high" {
		t.Fatalf("base resolved policy mutated: %+v", baseRC.ThinkingPolicy)
	}

	// 3. 返回给调用方的 ResolvedConfig.ThinkingPolicy 是独立 Clone：
	// 修改它不能污染注册表或后续 Resolve 的结果。
	rc1 := resolver.ResolveAlias("opencode:child-model")
	rc1.ThinkingPolicy.EffortCeiling = "low"
	rc1.ThinkingPolicy.EffortMap["xhigh"] = "none"
	rc1.ThinkingPolicy.Thresholds.ThinkCharsWarn = 1
	rc2 := resolver.ResolveAlias("opencode:child-model")
	assertMergedThinkingPolicy(t, rc2.ThinkingPolicy)
	assertMergedThinkingPolicy(t, r.LookupModelParams("opencode:child-model").ThinkingPolicy)

	// 4. 未配置 thinkingPolicy 的模型互不受影响 (仍为 nil)。
	plain := resolver.ResolveAlias("opencode:plain-model")
	if plain.ThinkingPolicy != nil {
		t.Fatalf("plain model should have nil ThinkingPolicy, got %+v", plain.ThinkingPolicy)
	}
	if plainParams := r.LookupModelParams("opencode:plain-model"); plainParams == nil || plainParams.ThinkingPolicy != nil {
		t.Fatalf("plain LookupModelParams should have nil ThinkingPolicy: %+v", plainParams)
	}

	// 5. Reload 清空默认模型策略后, 再次解析必须变回 nil (不残留旧指针)。
	r.Reload([]ProviderConfig{{
		Name: "opencode", BaseURL: "https://opencode.example.com/v1", APIKey: "sk-oc",
		Models: map[string]ModelConfig{
			"opencode:child-model": {MaxTokens: 100},
		},
	}})
	resolver.SetGlobal(GlobalConfig{DefaultModelAlias: "opencode:child-model"})
	if rc := resolver.Resolve("", ""); rc.ThinkingPolicy != nil {
		t.Fatalf("Reload removed thinkingPolicy but Resolve still returned %+v", rc.ThinkingPolicy)
	}
}

func assertMergedThinkingPolicy(t *testing.T, tp *thinkingpolicy.Config) {
	t.Helper()
	if tp == nil {
		t.Fatal("merged ThinkingPolicy is nil")
	}
	if !tp.NormalizeEffort || tp.EffortCeiling != "medium" || tp.DefaultEffort != "low" {
		t.Fatalf("scalar merge mismatch: %+v", tp)
	}
	if tp.EffortMap["xhigh"] != "high" || tp.EffortMap["max"] != "low" {
		t.Fatalf("EffortMap merge mismatch: %v", tp.EffortMap)
	}
	if tp.Thresholds == nil || tp.Thresholds.ThinkCharsWarn != 12000 {
		t.Fatalf("Thresholds merge mismatch: %+v", tp.Thresholds)
	}
}
