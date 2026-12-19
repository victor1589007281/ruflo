package modelconfig

import "testing"

func TestModelAliasInheritsBaseAndOverrides(t *testing.T) {
	r := NewProviderRegistry()
	r.RegisterProvider(ProviderConfig{
		Name:    "opencode",
		BaseURL: "https://opencode.example.com/zen/go/v1",
		APIKey:  "sk-oc",
		Models: map[string]ModelConfig{
			"opencode:deepseek-v4.1-flash": {
				MaxTokens:       65536,
				PromptCacheMode: "on",
				Protocol:        "openai-responses",
				Vision:          true,
			},
			"opencode:deepseek-v4.1-flash-ws": {
				AliasOf:         "opencode:deepseek-v4.1-flash",
				GatewayProtocol: "openai-responses-ws",
			},
		},
	})

	base := r.GetModel("opencode:deepseek-v4.1-flash")
	alias := r.GetModel("opencode:deepseek-v4.1-flash-ws")
	if base == nil || alias == nil {
		t.Fatalf("base/alias not registered: base=%v alias=%v", base, alias)
	}
	if alias.ProviderName != "deepseek-v4.1-flash" || alias.AliasOf != "opencode:deepseek-v4.1-flash" {
		t.Fatalf("alias should inherit actual model name: %+v", alias)
	}
	if alias.Params.Protocol != "openai-responses" || alias.Params.MaxTokens != 65536 || !alias.Params.Vision {
		t.Fatalf("alias should inherit base params: %+v", alias.Params)
	}
	if alias.Params.GatewayProtocol != "openai-responses-ws" {
		t.Fatalf("alias override lost: %+v", alias.Params)
	}
	if base.Params.GatewayProtocol != "" {
		t.Fatalf("base must not be mutated by alias: %+v", base.Params)
	}

	// 裸模型名反查必须优先命中真实模型，不能被别名随机吞掉。
	if got := r.LookupAliasByModelName("deepseek-v4.1-flash"); got != "opencode:deepseek-v4.1-flash" {
		t.Fatalf("bare lookup should pick real model, got %q", got)
	}
	if got := r.LookupAliasByModelName("deepseek-v4.1-flash-ws"); got != "opencode:deepseek-v4.1-flash-ws" {
		t.Fatalf("bare alias lookup failed, got %q", got)
	}

	resolver := NewConfigResolver(r, GlobalConfig{}, nil)
	rc := resolver.ResolveRegisteredAlias("opencode:deepseek-v4.1-flash-ws")
	if rc.ProviderName != "deepseek-v4.1-flash" || rc.GatewayProtocol != "openai-responses-ws" ||
		rc.AliasOf != "opencode:deepseek-v4.1-flash" || rc.Provider != "opencode" || rc.APIKey != "sk-oc" {
		t.Fatalf("resolved alias mismatch: %+v", rc)
	}
}

func TestModelAliasDanglingAndCycle(t *testing.T) {
	r := NewProviderRegistry()
	r.RegisterProvider(ProviderConfig{
		Name:    "opencode",
		BaseURL: "https://opencode.example.com/v1",
		APIKey:  "sk-oc",
		Models: map[string]ModelConfig{
			"opencode:missing-target": {AliasOf: "opencode:nope"},
			"opencode:a":              {AliasOf: "opencode:b"},
			"opencode:b":              {AliasOf: "opencode:a"},
		},
	})
	inv := r.InvalidAliases()
	for _, id := range []string{"opencode:missing-target", "opencode:a", "opencode:b"} {
		if inv[id] == "" {
			t.Fatalf("expected invalid alias %s, got %v", id, inv)
		}
		if r.GetModel(id) != nil {
			t.Fatalf("invalid alias %s should not be routable", id)
		}
	}
}
