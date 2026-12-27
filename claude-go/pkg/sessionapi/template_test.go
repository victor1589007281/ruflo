package sessionapi

import (
	"strings"
	"testing"
)

func TestSpecHashCoversDriftFieldsAndThreeStateTools(t *testing.T) {
	base := Spec{
		SystemPrompt: "p",
		Cwd:          "/work",
		ModelAlias:   "m",
		ToolProfile:  "analysis",
		AllowedTools: ToolsAllow("Read", "Grep"),
		MaxRunTokens: 100,
		App:          "internal:agent-graph",
		AppRef:       "ref-1",
	}
	h := SpecHash(base)
	if h == "" {
		t.Fatal("SpecHash 不应为空")
	}
	if SpecHash(base) != h {
		t.Fatal("SpecHash 必须稳定")
	}

	// ID/Name 不参与 hash (实例身份 / 展示名, 不是行为漂移字段)。
	withIdentity := base
	withIdentity.ID = "inst-1"
	withIdentity.Name = "展示名"
	if got := SpecHash(withIdentity); got != h {
		t.Fatalf("ID/Name 不应影响 hash: base=%s got=%s", h, got)
	}

	// 白名单顺序不影响语义 → 同 hash。
	reordered := base
	reordered.AllowedTools = ToolsAllow("Grep", "Read")
	if got := SpecHash(reordered); got != h {
		t.Fatalf("白名单顺序不应改变 hash: %s != %s", got, h)
	}

	// 三态必须不同: nil (不限) vs &[] (全拒) vs 非空白名单。
	nilTools := base
	nilTools.AllowedTools = nil
	emptyTools := base
	emptyTools.AllowedTools = ToolsDenyAll()
	if SpecHash(nilTools) == SpecHash(emptyTools) {
		t.Fatal("nil 与空切片必须产生不同 hash (三态保真)")
	}
	if SpecHash(emptyTools) == h {
		t.Fatal("空切片 (全拒) 与白名单必须产生不同 hash")
	}

	// 每个漂移字段单独变化都必须改变 hash。
	cases := map[string]func(*Spec){
		"SystemPrompt":     func(s *Spec) { s.SystemPrompt = "p2" },
		"Cwd":              func(s *Spec) { s.Cwd = "/other" },
		"ModelAlias":       func(s *Spec) { s.ModelAlias = "m2" },
		"ToolProfile":      func(s *Spec) { s.ToolProfile = "coding" },
		"AllowedTools":     func(s *Spec) { s.AllowedTools = ToolsAllow("Read") },
		"MaxRunTokens":     func(s *Spec) { s.MaxRunTokens = 101 },
		"App":              func(s *Spec) { s.App = "claimed:x" },
		"AppRef":           func(s *Spec) { s.AppRef = "ref-2" },
		"SubagentApproval": func(s *Spec) { v := false; s.SubagentApproval = &v },
	}
	for name, mutate := range cases {
		changed := base
		mutate(&changed)
		if got := SpecHash(changed); got == h {
			t.Errorf("字段 %s 变化后 hash 未变", name)
		}
	}
}

func TestSpecHashDoesNotMutateAllowedTools(t *testing.T) {
	in := []string{"Read", "Grep"}
	sp := Spec{AllowedTools: &in}
	_ = SpecHash(sp)
	if in[0] != "Read" || in[1] != "Grep" {
		t.Fatalf("SpecHash 不应修改调用方切片: %v", in)
	}
}

func TestMergeTemplateThreeStateAndOverrides(t *testing.T) {
	tpl := LookupTemplateOrFatal(t, "verify.reviewer")

	// 全部 override 为零值 → 原样继承模板。
	inherited := MergeTemplate(tpl, Spec{ID: "v-1"})
	if inherited.ID != "v-1" {
		t.Errorf("ID 应来自 override, 得到 %q", inherited.ID)
	}
	if inherited.SystemPrompt != tpl.Spec.SystemPrompt || inherited.ToolProfile != tpl.Spec.ToolProfile ||
		inherited.MaxRunTokens != tpl.Spec.MaxRunTokens || inherited.App != tpl.Spec.App {
		t.Errorf("零值 override 应继承模板: %+v", inherited)
	}
	if inherited.AllowedTools == nil || strings.Join(*inherited.AllowedTools, ",") != strings.Join(*tpl.Spec.AllowedTools, ",") {
		t.Errorf("nil AllowedTools 应继承模板白名单: %v", inherited.AllowedTools)
	}

	// override &[] → 显式全拒, 不被模板覆盖。
	deny := MergeTemplate(tpl, Spec{AllowedTools: ToolsDenyAll()})
	if deny.AllowedTools == nil || len(*deny.AllowedTools) != 0 {
		t.Errorf("override &[] 应保留全拒三态, 得到 %v", deny.AllowedTools)
	}

	// override 非 nil 非空 → 整份替换 (不是并集)。
	replaced := MergeTemplate(tpl, Spec{AllowedTools: ToolsAllow("Read")})
	if replaced.AllowedTools == nil || strings.Join(*replaced.AllowedTools, ",") != "Read" {
		t.Errorf("override 白名单应整份替换, 得到 %v", replaced.AllowedTools)
	}

	// override 标量字段与 Name/App 覆盖。
	override := Spec{
		Name:         "自定义名",
		SystemPrompt: "自定义人格",
		Cwd:          "/tmp/work",
		ModelAlias:   "fast",
		MaxRunTokens: 1234,
		App:          "internal:other",
		AppRef:       "ref-x",
	}
	got := MergeTemplate(tpl, override)
	if got.Name != override.Name || got.SystemPrompt != override.SystemPrompt ||
		got.Cwd != override.Cwd || got.ModelAlias != override.ModelAlias ||
		got.MaxRunTokens != override.MaxRunTokens || got.App != override.App || got.AppRef != override.AppRef {
		t.Errorf("override 字段未生效: %+v", got)
	}
	if got.ToolProfile != tpl.Spec.ToolProfile {
		t.Errorf("未提供 ToolProfile 时不应改动模板档位, 得到 %q", got.ToolProfile)
	}
	// ID 不在 override 时沿用模板 (内置模板没有 ID → 留空)。
	if got.ID != tpl.Spec.ID {
		t.Errorf("ID 应沿用模板: %q vs %q", got.ID, tpl.Spec.ID)
	}
}

func TestMergeTemplateDoesNotInventToolProfile(t *testing.T) {
	empty := SessionTemplate{Name: "empty", Spec: Spec{SystemPrompt: "p"}}
	got := MergeTemplate(empty, Spec{ID: "x"})
	if got.ToolProfile != "" {
		t.Fatalf("模板与 override 都未给 ToolProfile 时不得猜测, 得到 %q", got.ToolProfile)
	}
	if got.AllowedTools != nil {
		t.Fatalf("模板与 override 都未给 AllowedTools 时应保持 nil, 得到 %v", got.AllowedTools)
	}
	// override 指明档位则采用。
	got = MergeTemplate(empty, Spec{ID: "x", ToolProfile: "coding"})
	if got.ToolProfile != "coding" {
		t.Fatalf("override ToolProfile 未生效: %q", got.ToolProfile)
	}
}

func TestBuiltinTemplatesImmutableAndValid(t *testing.T) {
	tpls := BuiltinTemplates()
	if len(tpls) < 2 {
		t.Fatalf("至少应有 verify.reviewer 与 dev.coder, 得到 %d", len(tpls))
	}
	seen := map[string]bool{}
	for _, tpl := range tpls {
		seen[tpl.Name] = true
		if tpl.Name == "" || tpl.Version <= 0 || tpl.Hash == "" {
			t.Errorf("模板元信息不完整: %+v", tpl)
		}
		if tpl.Hash != SpecHash(tpl.Spec) {
			t.Errorf("模板 %s Hash 与 SpecHash 不一致", tpl.Name)
		}
		if tpl.Spec.App != "internal:agent-graph" {
			t.Errorf("模板 %s App 应为 internal:agent-graph, 得到 %q", tpl.Name, tpl.Spec.App)
		}
		if tpl.Spec.MaxRunTokens <= 0 {
			t.Errorf("模板 %s 必须有有限 MaxRunTokens, 得到 %d", tpl.Name, tpl.Spec.MaxRunTokens)
		}
	}
	if !seen["verify.reviewer"] || !seen["dev.coder"] {
		t.Fatalf("缺少内置模板: %v", seen)
	}

	rev, ok := LookupTemplate("verify.reviewer")
	if !ok {
		t.Fatal("查不到 verify.reviewer")
	}
	if rev.Spec.ToolProfile != "analysis" {
		t.Errorf("verify.reviewer 应为只读 analysis 档, 得到 %q", rev.Spec.ToolProfile)
	}
	if rev.Spec.AllowedTools == nil {
		t.Fatal("verify.reviewer 必须有只读白名单")
	}
	allow := map[string]bool{}
	for _, n := range *rev.Spec.AllowedTools {
		allow[n] = true
	}
	for _, must := range []string{"Read", "Glob", "Grep", "code_intel_query"} {
		if !allow[must] {
			t.Errorf("verify.reviewer 白名单缺 %s: %v", must, *rev.Spec.AllowedTools)
		}
	}
	for _, deny := range []string{"Bash", "Write", "StrReplace"} {
		if allow[deny] {
			t.Errorf("verify.reviewer 不应允许写/执行工具 %s", deny)
		}
	}

	coder, ok := LookupTemplate("dev.coder")
	if !ok {
		t.Fatal("查不到 dev.coder")
	}
	if coder.Spec.ToolProfile != "coding" {
		t.Errorf("dev.coder 应为 coding 档, 得到 %q", coder.Spec.ToolProfile)
	}
	if coder.Spec.AllowedTools == nil {
		t.Fatal("dev.coder 应有工具白名单")
	}
	callow := map[string]bool{}
	for _, n := range *coder.Spec.AllowedTools {
		callow[n] = true
	}
	for _, must := range []string{"Read", "Write", "StrReplace", "Bash"} {
		if !callow[must] {
			t.Errorf("dev.coder 白名单缺 %s: %v", must, *coder.Spec.AllowedTools)
		}
	}

	// 未知模板。
	if _, ok := LookupTemplate("no.such.template"); ok {
		t.Fatal("未知模板不应命中")
	}

	// 深拷贝: 修改 Lookup 返回值不影响注册表。
	(*rev.Spec.AllowedTools)[0] = "Bash"
	revAgain, _ := LookupTemplate("verify.reviewer")
	if (*revAgain.Spec.AllowedTools)[0] == "Bash" {
		t.Fatal("LookupTemplate 返回的 AllowedTools 与注册表共享底层数组")
	}
	// 修改 BuiltinTemplates 返回切片也不影响注册表。
	revAgain.Spec.AllowedTools = ToolsAllow("Bash")
	tpls2 := BuiltinTemplates()
	for _, tpl := range tpls2 {
		if tpl.Name == "verify.reviewer" {
			for _, n := range *tpl.Spec.AllowedTools {
				if n == "Bash" {
					t.Fatal("BuiltinTemplates 返回值与注册表共享切片")
				}
			}
		}
	}
}

func LookupTemplateOrFatal(t *testing.T, name string) SessionTemplate {
	t.Helper()
	tpl, ok := LookupTemplate(name)
	if !ok {
		t.Fatalf("查不到模板 %s", name)
	}
	return tpl
}
