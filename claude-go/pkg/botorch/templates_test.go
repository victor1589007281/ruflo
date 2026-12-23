package botorch

import (
	"strings"
	"testing"

	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/sessionapi"
)

func TestBuildWorkerSpecDefaultsAndThreeStateAllowedTools(t *testing.T) {
	spec := BuildWorkerSpec("sub_1", botcontract.DispatchRequest{
		Role: "perf", Title: "压测 50k",
	}, ModelCwd{})
	if spec.ModelAlias != botcontract.DefaultModelAlias {
		t.Fatalf("default model alias = %q, want %q", spec.ModelAlias, botcontract.DefaultModelAlias)
	}
	if spec.ToolProfile != "coding" {
		t.Fatalf("default tool profile = %q, want coding", spec.ToolProfile)
	}
	if spec.AllowedTools == nil || len(*spec.AllowedTools) == 0 {
		t.Fatalf("default AllowedTools must be non-empty pointer")
	}
	hasDecision := false
	for _, n := range *spec.AllowedTools {
		if n == "bot_request_decision" {
			hasDecision = true
		}
	}
	if !hasDecision || !strings.Contains(spec.SystemPrompt, "蜂") {
		t.Fatalf("default prompt/spec missing bridge tool or bee persona: hasDecision=%v prompt=%s", hasDecision, spec.SystemPrompt)
	}

	// 优先级：req > mc > default；显式空切片 deny-all 不强行加白
	emptyAllow := []string{}
	spec2 := BuildWorkerSpec("sub_2", botcontract.DispatchRequest{
		ModelAlias:   "gpt-custom",
		Cwd:          "/tmp/custom-cwd",
		AllowedTools: emptyAllow,
	}, ModelCwd{ModelAlias: "mc-model", Cwd: "/tmp/mc-cwd"})
	if spec2.ModelAlias != "gpt-custom" || spec2.Cwd != "/tmp/custom-cwd" {
		t.Fatalf("req model/cwd precedence failed: %+v", spec2)
	}
	if spec2.AllowedTools == nil || len(*spec2.AllowedTools) != 0 {
		t.Fatalf("explicit empty AllowedTools must stay non-nil empty pointer (deny all), got %+v", spec2.AllowedTools)
	}

	// 显式非空白名单不强行追加桥接工具（注释说明的契约）
	spec3 := BuildWorkerSpec("sub_3", botcontract.DispatchRequest{
		AllowedTools: []string{"Read"},
	}, ModelCwd{ModelAlias: "mc-model", Cwd: "/tmp/mc-cwd"})
	if spec3.ModelAlias != "mc-model" || spec3.Cwd != "/tmp/mc-cwd" {
		t.Fatalf("mc fallback failed: %+v", spec3)
	}
	if spec3.AllowedTools == nil || len(*spec3.AllowedTools) != 1 || (*spec3.AllowedTools)[0] != "Read" {
		t.Fatalf("explicit whitelist must not be modified, got %+v", spec3.AllowedTools)
	}
}

func TestSpeciesForRoleAndTemplates(t *testing.T) {
	cases := []struct {
		role string
		want string
	}{
		{"perf", botcontract.SpeciesBee},
		{"性能压测", botcontract.SpeciesBee},
		{"reviewer", botcontract.SpeciesOwl},
		{"代码审阅", botcontract.SpeciesOwl},
		{"diagnostician", botcontract.SpeciesFox},
		{"支付根因定位", botcontract.SpeciesFox},
		{"dev_lead", botcontract.SpeciesDog},
		{"研发主力", botcontract.SpeciesDog},
		{"curator", botcontract.SpeciesSquirrel},
		{"记忆策展", botcontract.SpeciesSquirrel},
		{"otter", botcontract.SpeciesOtter},
		{"支付会话排查", botcontract.SpeciesOtter},
		{"orch", botcontract.SpeciesOctopus},
		{"workflow 编排", botcontract.SpeciesOctopus},
		{"general", botcontract.SpeciesDog},
		{"完全不认识的岗位", botcontract.SpeciesDog},
	}
	for _, tc := range cases {
		sp, color := SpeciesForRole(tc.role)
		if sp != tc.want {
			t.Fatalf("SpeciesForRole(%q) species = %s, want %s", tc.role, sp, tc.want)
		}
		if !strings.HasPrefix(color, "#") {
			t.Fatalf("SpeciesForRole(%q) color = %q, want hex color", tc.role, color)
		}
	}

	tpl := WorkerTemplate("fox", "根因诊断")
	if tpl.Version != 1 || tpl.Name == "" || tpl.Hash == "" {
		t.Fatalf("bad template: %+v", tpl)
	}
	if tpl.Hash != sessionapi.SpecHash(tpl.Spec) {
		t.Fatalf("template hash mismatch: %s vs %s", tpl.Hash, sessionapi.SpecHash(tpl.Spec))
	}
	if tpl.Spec.AllowedTools == nil {
		t.Fatal("template AllowedTools must not be nil")
	}
	foundBridge := false
	for _, n := range *tpl.Spec.AllowedTools {
		if n == "bot_request_decision" {
			foundBridge = true
		}
	}
	if !foundBridge {
		t.Fatalf("template AllowedTools must contain bot_request_decision: %v", *tpl.Spec.AllowedTools)
	}

	// ValidateAllowedTools 对缺 bridge 的非空白名单补上
	tools := &[]string{"Read"}
	got := ValidateAllowedTools(tools)
	if len(*got) != 2 {
		t.Fatalf("ValidateAllowedTools should append bridge tool: %v", *got)
	}
	// 不修改调用方原切片
	if len(*tools) != 1 {
		t.Fatal("ValidateAllowedTools mutated caller slice")
	}
	if p := PersonaPrompt("owl", "审阅"); !strings.Contains(p, "猫头鹰") || !strings.Contains(p, "审阅") {
		t.Fatalf("unexpected persona prompt: %s", p)
	}
}
