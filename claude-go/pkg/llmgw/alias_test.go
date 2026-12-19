package llmgw

import "testing"

func TestRouteAndUpstreamModelForAlias(t *testing.T) {
	base := Route{
		Provider: "opencode",
		BaseURL:  "https://opencode.example.com/zen/go/v1",
		Models:   []string{"deepseek-v4.1-flash"},
	}
	alias := Route{
		Provider: "opencode",
		BaseURL:  "https://opencode.example.com/zen/go/v1",
		Protocol: "openai-responses-ws",
		ModelAliases: map[string]string{
			"opencode:deepseek-v4.1-flash-ws": "deepseek-v4.1-flash",
			"deepseek-v4.1-flash-ws":          "deepseek-v4.1-flash",
		},
	}
	s := &Server{routes: []Route{base, alias}}

	for _, req := range []string{
		"opencode:deepseek-v4.1-flash-ws",
		"deepseek-v4.1-flash-ws",
	} {
		rt := s.route(req)
		if rt == nil || rt.Protocol != "openai-responses-ws" {
			t.Fatalf("route(%q) should select WS alias route, got %+v", req, rt)
		}
		if got := upstreamModel(rt, req); got != "deepseek-v4.1-flash" {
			t.Fatalf("upstreamModel(%q) = %q", req, got)
		}
	}
	rt := s.route("opencode:deepseek-v4.1-flash")
	if rt == nil || rt.Protocol != "" {
		t.Fatalf("base model should keep base route, got %+v", rt)
	}
	if got := upstreamModel(rt, "opencode:deepseek-v4.1-flash"); got != "deepseek-v4.1-flash" {
		t.Fatalf("base upstream model = %q", got)
	}
	// ollama 风格裸名里的冒号不能被当成 provider 前缀剥掉。
	if got := upstreamModel(rt, "gemma4:26b-a4b-it-qat"); got != "gemma4:26b-a4b-it-qat" {
		t.Fatalf("colon-containing bare model was stripped: %q", got)
	}
}
