package main

import (
	"testing"

	"github.com/anthropic/claude-go/pkg/agent/modelconfig"
	"github.com/anthropic/claude-go/pkg/api"
)

// TestBuildClientGatewayProtocol 锁定 anthropic-gateway 对 gatewayProtocol/upstreamBaseUrl
// 的解释: 默认沿用 protocol 与 provider baseUrl; 配了 gatewayProtocol 才切换出站传输,
// 配了 upstreamBaseUrl 才替换出站根地址。客户端仍对网关说 Anthropic, 这里只影响
// "网关→上游"这一跳。
func TestBuildClientGatewayProtocol(t *testing.T) {
	plain := buildClient(modelconfig.ResolvedConfig{
		BaseURL:      "https://opencode.ai/zen/go/v1",
		ProviderName: "deepseek-v4.1-flash",
		Protocol:     "openai-responses",
	})
	if plain.Protocol != "openai-responses" {
		t.Fatalf("未配 gatewayProtocol 时应沿用 protocol, 实际 %q", plain.Protocol)
	}
	if plain.BaseURL != "https://opencode.ai/zen/go/v1" {
		t.Fatalf("未配 upstreamBaseUrl 时应沿用 provider baseUrl, 实际 %q", plain.BaseURL)
	}

	ws := buildClient(modelconfig.ResolvedConfig{
		BaseURL:         "https://opencode.ai/zen/go/v1",
		UpstreamBaseURL: "https://opencode.ai/inference/go/openai/v1/", // 尾斜杠应被裁掉
		ProviderName:    "deepseek-v4.1-flash",
		Protocol:        "openai-responses",
		GatewayProtocol: api.ProtocolOpenAIResponsesWS,
	})
	if ws.Protocol != api.ProtocolOpenAIResponsesWS {
		t.Fatalf("gatewayProtocol 未覆盖出站传输: %q", ws.Protocol)
	}
	if ws.BaseURL != "https://opencode.ai/inference/go/openai/v1" {
		t.Fatalf("upstreamBaseUrl 未覆盖出站根地址: %q", ws.BaseURL)
	}
}

// TestOutboundTransport: 分派必须看 gatewayProtocol 覆盖后的传输。
// 回归背景: deepseek-v4.1-flash 的 protocol 为空 (anthropic 原生), 只配了
// gatewayProtocol=openai-responses-ws。若分派仍用 rc.Protocol, 请求会走
// passthrough 分支, 覆盖配置静默失效 (实测日志 protocol=anthropic 却声称 ws)。
func TestOutboundTransport(t *testing.T) {
	cases := []struct {
		name string
		rc   modelconfig.ResolvedConfig
		want string
	}{
		{"默认 anthropic", modelconfig.ResolvedConfig{}, ""},
		{"显式协议", modelconfig.ResolvedConfig{Protocol: "openai-responses"}, "openai-responses"},
		{"覆盖优先", modelconfig.ResolvedConfig{Protocol: "openai", GatewayProtocol: api.ProtocolOpenAIResponsesWS}, api.ProtocolOpenAIResponsesWS},
		{"仅覆盖 (anthropic 原生)", modelconfig.ResolvedConfig{GatewayProtocol: api.ProtocolOpenAIResponsesWS}, api.ProtocolOpenAIResponsesWS},
	}
	for _, c := range cases {
		if got := outboundTransport(c.rc); got != c.want {
			t.Fatalf("%s: outboundTransport=%q, want %q", c.name, got, c.want)
		}
	}
}
