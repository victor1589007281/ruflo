package codeintel

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// p2p3WriteFakeNode 写一个可执行 shell 脚本冒充 node：记录 argv 到 FAKE_ARGV_LOG，按模式吐 JSON。
// 全程不启动真实 node/gitnexus，只在本测试的临时目录内执行。
func p2p3WriteFakeNode(t *testing.T) (scriptPath, gnPath, argLog string) {
	t.Helper()
	dir := t.TempDir()
	script := filepath.Join(dir, "fake-node.sh")
	gnPath = filepath.Join(dir, "gitnexus.js")
	if err := os.WriteFile(gnPath, []byte("// fake entry\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	body := `#!/bin/sh
if [ -n "$FAKE_ARGV_LOG" ]; then
  printf 'CALL' >> "$FAKE_ARGV_LOG"
  for a in "$@"; do printf '|%s' "$a" >> "$FAKE_ARGV_LOG"; done
  printf '\n' >> "$FAKE_ARGV_LOG"
fi
mode="${FAKE_GITNEXUS_MODE:-graph_hit}"
sub="$2"
case "$mode" in
  graph_hit)
    if [ "$sub" = "impact" ]; then
      printf '{"target":"%s","impactedCount":3,"risk":"LOW","callers":[{"name":"c1"}]}\n' "$3"
    else
      printf '{"symbol":{"name":"%s","filePath":"src/a.go"},"incoming":{"calls":[{"name":"callerA"}]},"outgoing":{"calls":[{"name":"helperB"}]}}\n' "$3"
    fi
    ;;
  impact_unknown)
    printf '{"impactedCount":0,"risk":"UNKNOWN","status":"not_found","target":null}\n'
    ;;
  context_not_found)
    printf '{"status":"not_found"}\n'
    ;;
  *)
    printf '{"status":"error","error":"unexpected mode"}\n'
    ;;
esac
exit 0
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return script, gnPath, filepath.Join(dir, "argv.log")
}

// p2p3SetupMCPFakeTools 通过 CLAUDE_GO_NODE_PATH/CLAUDE_GO_GITNEXUS_PATH 注入假工具，
// 让 NewEngine 内部的 DiscoverTools 也不触碰宿主真实 CLI。不可与 t.Parallel 同用。
func p2p3SetupMCPFakeTools(t *testing.T, script, gnPath string) {
	t.Helper()
	ResetToolPaths()
	t.Cleanup(ResetToolPaths)
	t.Setenv("CLAUDE_GO_NODE_PATH", script)
	t.Setenv("CLAUDE_GO_GITNEXUS_PATH", gnPath)
	t.Setenv("CLAUDE_GO_GRAPHIFY_PATH", "")
}

func p2p3NewEngineWithFakeGitNexus(t *testing.T, repo string) (*Engine, string) {
	t.Helper()
	script, gnPath, logPath := p2p3WriteFakeNode(t)
	e := NewEngine(repo)
	e.GitNexus.paths = &ToolPaths{NodePath: script, GitNexusPath: gnPath}
	return e, logPath
}

func TestImpactTargetPriorityAndDepth(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "src", "a.go"), []byte("package src\nfunc buildEngine() {}\nfunc caller() { buildEngine() }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1) target 优先于 file_path，depth > 0 传 --depth
	t.Setenv("FAKE_GITNEXUS_MODE", "graph_hit")
	e, logPath := p2p3NewEngineWithFakeGitNexus(t, repo)
	t.Setenv("FAKE_ARGV_LOG", logPath)
	qr, err := e.Impact("main", ImpactQuery{Target: "buildEngine", FilePath: "src/a.go", Depth: 4})
	if err != nil {
		t.Fatalf("Impact failed: %v", err)
	}
	m, ok := qr.Results.(map[string]interface{})
	if !ok {
		t.Fatalf("Results type = %T", qr.Results)
	}
	if m["impactedCount"].(float64) != 3 || m["risk"] != "LOW" {
		t.Fatalf("unexpected graph impact result: %#v", m)
	}
	if fb, exists := m["isFallback"]; exists && fb == true {
		t.Fatalf("graph hit must not set isFallback=true: %#v", m)
	}
	raw, _ := os.ReadFile(logPath)
	logTxt := string(raw)
	if !strings.Contains(logTxt, "|impact|buildEngine|") {
		t.Fatalf("gitnexus should be called with target buildEngine, argv log:\n%s", logTxt)
	}
	if strings.Contains(logTxt, "|impact|src/a.go|") {
		t.Fatalf("file_path must not win over target:\n%s", logTxt)
	}
	if !strings.Contains(logTxt, "|--depth|4") {
		t.Fatalf("expected --depth 4 in argv:\n%s", logTxt)
	}

	// 2) file_path 旧别名兼容（target 空时用 file_path）；depth=0 不传 --depth
	t.Setenv("FAKE_GITNEXUS_MODE", "graph_hit")
	_ = os.Truncate(logPath, 0)
	qr, err = e.Impact("main", ImpactQuery{FilePath: "buildEngine", Depth: 0})
	if err != nil {
		t.Fatalf("Impact legacy file_path failed: %v", err)
	}
	raw, _ = os.ReadFile(logPath)
	logTxt = string(raw)
	if !strings.Contains(logTxt, "|impact|buildEngine|") || strings.Contains(logTxt, "--depth") {
		t.Fatalf("legacy alias or depth=0 arg wrong:\n%s", logTxt)
	}

	// 3) 两者都空 -> 参数错
	if _, err := e.Impact("main", ImpactQuery{}); !errors.Is(err, ErrEmptyQueryTarget) {
		t.Fatalf("empty impact target should return ErrEmptyQueryTarget, got %v", err)
	}
}

func TestImpactMissFallbackHonestContract(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "src", "build.go"), []byte("package src\nfunc buildHelper() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_GITNEXUS_MODE", "impact_unknown")
	e, _ := p2p3NewEngineWithFakeGitNexus(t, repo)

	// 文件路径入参：isFallback=true + found + impactHint 明确指出应填符号名，绝不假成功 risk=UNKNOWN
	qr, err := e.Impact("main", ImpactQuery{Target: "src/build.go"})
	if err != nil {
		t.Fatalf("Impact fallback returned err: %v", err)
	}
	m := qr.Results.(map[string]interface{})
	if m["isFallback"] != true || m["engine"] != "native_fallback" {
		t.Fatalf("want isFallback=true engine=native_fallback, got %#v", m)
	}
	if m["warning"] == nil || m["warning"] == "" {
		t.Fatalf("missing warning: %#v", m)
	}
	if _, ok := m["found"].(bool); !ok {
		t.Fatalf("found must be bool, got %T", m["found"])
	}
	hint, _ := m["impactHint"].(string)
	if !strings.Contains(hint, "未找到目标符号") || !strings.Contains(hint, "impact 的 target 需填符号名而非文件路径") || !strings.Contains(hint, "navigate") {
		t.Fatalf("impactHint incomplete: %q", hint)
	}
	if m["risk"] == "UNKNOWN" {
		t.Fatalf("must never pass through fake risk=UNKNOWN: %#v", m)
	}

	// 不存在的符号名 -> found=false，MCP toolQuery 出口 isError=true 且正文仍是完整 JSON
	mcpModeSetup := func() *MCPServerV2 {
		script, gnPath, _ := p2p3WriteFakeNode(t)
		p2p3SetupMCPFakeTools(t, script, gnPath)
		return NewMCPServerV2("")
	}
	t.Setenv("FAKE_GITNEXUS_MODE", "impact_unknown")
	srv := mcpModeSetup()
	args, _ := json.Marshal(map[string]interface{}{
		"repo_path": repo, "query_type": "impact", "target": "NoSuchSymbolXYZ987",
	})
	text, isErr := srv.toolQuery(args)
	if !isErr {
		t.Fatalf("expected isError=true for found=false impact, got text=%s", text)
	}
	var out map[string]interface{}
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("toolQuery body must stay structured JSON: %v, body=%s", err, text)
	}
	if out["found"] != false || out["isFallback"] != true || out["impactHint"] == "" {
		t.Fatalf("unexpected fallback JSON body: %#v", out)
	}

	// 缺 target 与 file_path -> isError=true 参数错
	text, isErr = srv.toolQuery(json.RawMessage(`{"repo_path":"` + repo + `","query_type":"impact"}`))
	if !isErr || !strings.Contains(text, "missing file_path") {
		t.Fatalf("expected parameter error for empty impact args, got isErr=%v text=%s", isErr, text)
	}
}

func TestIsGitNexusMissExpandedShapes(t *testing.T) {
	cases := []struct {
		name string
		m    map[string]interface{}
		want bool
	}{
		{"error key", map[string]interface{}{"error": "Target foo not found", "target": "foo"}, true},
		{"target null", map[string]interface{}{"target": nil, "impactedCount": float64(0)}, true},
		{"status not_found", map[string]interface{}{"status": "not_found"}, true},
		{"status error", map[string]interface{}{"status": "error"}, true},
		{"risk UNKNOWN 0 count", map[string]interface{}{"risk": "UNKNOWN", "impactedCount": float64(0)}, true},
		{"ambiguous with candidates kept", map[string]interface{}{"status": "ambiguous", "candidates": []interface{}{map[string]interface{}{"name": "a"}}}, false},
		{"normal impact hit", map[string]interface{}{"target": "foo", "impactedCount": float64(5), "risk": "HIGH"}, false},
		{"normal context hit", map[string]interface{}{"symbol": map[string]interface{}{"name": "foo"}, "incoming": map[string]interface{}{}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			qr := &QueryResult{Results: tc.m}
			if got := isGitNexusMiss(qr); got != tc.want {
				t.Fatalf("isGitNexusMiss=%v want %v for %#v", got, tc.want, tc.m)
			}
		})
	}
}

func TestValidateQueryTargetExtImpact(t *testing.T) {
	if err := ValidateQueryTargetExt("impact", "", "", "", "buildEngine"); err != nil {
		t.Fatalf("target-only impact must pass: %v", err)
	}
	if err := ValidateQueryTargetExt("impact", "symIgnored", "", "", ""); !errors.Is(err, ErrEmptyQueryTarget) {
		t.Fatalf("impact must reject symbol-only fallback input: %v", err)
	}
}

func TestFindRefsGraphPlusTextAndFallback(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "dist"), 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(repo, "src", "a.go"), []byte("package src\nfunc buildEngine() {}\nfunc callerA() { buildEngine() }\n"), 0o644)
	os.WriteFile(filepath.Join(repo, "dist", "bundle.js"), []byte("function buildEngine(){ return 'buildEngine' }\n"), 0o644)

	// 图谱命中：保留 symbol/incoming/outgoing 同时补 textMatches，isFallback=false，且排除 dist
	t.Setenv("FAKE_GITNEXUS_MODE", "graph_hit")
	e, _ := p2p3NewEngineWithFakeGitNexus(t, repo)
	qr, err := e.FindRefs("main", NavigateQuery{Symbol: "buildEngine", FilePath: "src/a.go"})
	if err != nil {
		t.Fatalf("FindRefs err: %v", err)
	}
	m := qr.Results.(map[string]interface{})
	if m["isFallback"] != false {
		t.Fatalf("want isFallback=false on graph hit: %#v", m)
	}
	if m["symbol"] == nil || m["incoming"] == nil || m["outgoing"] == nil {
		t.Fatalf("graph keys lost: %#v", m)
	}
	tm, ok := m["textMatches"].([]map[string]interface{})
	if !ok || len(tm) == 0 {
		t.Fatalf("textMatches missing or wrong type %T: %#v", m["textMatches"], m["textMatches"])
	}
	for _, item := range tm {
		f, _ := item["file"].(string)
		if isBuildArtifactPath(f) {
			t.Fatalf("dist/build artifact leaked into textMatches: %q", f)
		}
		if _, hasLine := item["line"]; !hasLine || item["text"] == nil {
			t.Fatalf("textMatch missing line/text: %#v", item)
		}
	}
	if s, _ := m["summary"].(string); !strings.Contains(s, "graph calls") || !strings.Contains(s, "textMatches") {
		t.Fatalf("summary should explain graphCalls vs textMatches: %q", s)
	}
	// MCP 序列化出口保留新字段
	ser := MarshalQueryResultsForTool(qr)
	var round map[string]interface{}
	if err := json.Unmarshal([]byte(ser), &round); err != nil {
		t.Fatalf("MarshalQueryResultsForTool invalid JSON: %v", err)
	}
	if round["isFallback"] != false || round["textMatches"] == nil || round["summary"] == nil {
		t.Fatalf("serialized MCP result dropped fields: %s", ser)
	}

	// 图谱 miss：返回 native references，isFallback=true + warning + textMatches
	t.Setenv("FAKE_GITNEXUS_MODE", "context_not_found")
	qr2, err := e.FindRefs("main", NavigateQuery{Symbol: "buildEngine"})
	if err != nil {
		t.Fatalf("FindRefs fallback err: %v", err)
	}
	m2 := qr2.Results.(map[string]interface{})
	if m2["isFallback"] != true || m2["engine"] != "native_references" {
		t.Fatalf("miss branch must mark isFallback=true engine=native_references: %#v", m2)
	}
	if m2["warning"] == nil || m2["warning"] == "" || m2["textMatches"] == nil {
		t.Fatalf("miss branch missing warning/textMatches: %#v", m2)
	}
}

func TestNativeFallbackMarkersAndRgGrepExclusions(t *testing.T) {
	repo := t.TempDir()
	dirs := []string{"src", "dist", "build", "node_modules", "public/assets", "assets"}
	for _, d := range dirs {
		if err := os.MkdirAll(filepath.Join(repo, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	const tok = "uniqCoreIntelToken42"
	for name, rel := range map[string]string{
		"src/a.go":             "package src\nfunc uniqCoreIntelToken42() {}\n",
		"dist/bundle.js":       "const x = uniqCoreIntelToken42;\n",
		"build/out.js":         "const y = uniqCoreIntelToken42;\n",
		"node_modules/dep.js":  "uniqCoreIntelToken42();\n",
		"public/assets/app.js": "uniqCoreIntelToken42();\n",
	} {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(rel), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	ne := NewNativeEngine(repo)
	refQR, err := ne.FindReferences(tok, 50)
	if err != nil {
		t.Fatal(err)
	}
	rm := refQR.Results.(map[string]interface{})
	if rm["isFallback"] != true || rm["engine"] != "native_references" || rm["warning"] == "" {
		t.Fatalf("FindReferences fallback markers missing: %#v", rm)
	}
	for _, item := range rm["references"].([]map[string]interface{}) {
		if isBuildArtifactPath(item["file"].(string)) {
			t.Fatalf("FindReferences returned build artifact match: %#v", item)
		}
	}

	fbQR, err := ne.FallbackSearch(tok)
	if err != nil {
		t.Fatal(err)
	}
	fm := fbQR.Results.(map[string]interface{})
	if fm["isFallback"] != true || fm["engine"] != "native_fallback" || fm["warning"] == "" {
		t.Fatalf("FallbackSearch markers missing: %#v", fm)
	}
	ser := MarshalQueryResultsForTool(fbQR)
	if !strings.Contains(ser, `"isFallback": true`) || !strings.Contains(ser, `"engine": "native_fallback"`) {
		t.Fatalf("MarshalQueryResultsForTool must preserve fallback markers: %s", ser)
	}

	// 参数列表直接检查（exec.Command 传参，无 shell 转义）
	rgArgs := strings.Join(buildRgArgs("foo bar'\"baz", repo, 30, true), "\n")
	for _, want := range []string{"--glob\n!dist/**", "!build/**", "!node_modules/**", "!**/public/assets/**", "!**/assets/*.js", "--max-filesize\n512K"} {
		if !strings.Contains(rgArgs, want) {
			t.Fatalf("buildRgArgs missing %q:\n%s", want, rgArgs)
		}
	}
	grepArgs := strings.Join(buildGrepArgs(tok, repo, 30, false), "\n")
	for _, want := range []string{"--exclude-dir=dist", "--exclude-dir=node_modules", "--exclude-dir=build", "--exclude-dir=.git"} {
		if !strings.Contains(grepArgs, want) {
			t.Fatalf("buildGrepArgs missing %q:\n%s", want, grepArgs)
		}
	}
	// grepSearchWord 兜底路径同样排除 dist/build/node_modules
	gm := ne.grepSearchWord(tok, 50)
	for _, item := range gm {
		f := item["file"].(string)
		for _, bad := range []string{"/dist/", "/build/", "/node_modules/"} {
			if strings.Contains(f, bad) {
				t.Fatalf("grepSearchWord leaked %s in %s", bad, f)
			}
		}
	}
}

func TestMCPToolsListSchemaDescriptions(t *testing.T) {
	srv := NewMCPServerV2("")
	tools := srv.toolsList()
	var qTool, bTool *mcpTool
	for i := range tools {
		switch tools[i].Name {
		case "code_intel_query":
			qTool = &tools[i]
		case "code_intel_branch":
			bTool = &tools[i]
		}
	}
	if qTool == nil || bTool == nil {
		t.Fatalf("code_intel tools missing from toolsList")
	}
	var schema map[string]interface{}
	if err := json.Unmarshal(qTool.InputSchema, &schema); err != nil {
		t.Fatalf("query schema invalid JSON: %v", err)
	}
	props := schema["properties"].(map[string]interface{})
	tg := props["target"].(map[string]interface{})["description"].(string)
	if !strings.Contains(tg, "buildEngine") || !strings.Contains(tg, "symbol") {
		t.Fatalf("impact target description not explicit enough: %q", tg)
	}
	fp := props["file_path"].(map[string]interface{})["description"].(string)
	if !strings.Contains(fp, "disambiguation") || !strings.Contains(fp, "NOT") {
		t.Fatalf("file_path description must state disambiguation-only: %q", fp)
	}
	if bTool.Description == "" || !strings.Contains(bTool.Description, "switch") || !strings.Contains(bTool.Description, "does NOT execute git checkout") {
		t.Fatalf("branch description must honestly explain switch hint-only behavior: %q", bTool.Description)
	}
}

func TestMCPFindRefsAndGodNodesEndToEnd(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(repo, "src", "a.go"), []byte("package src\nfunc buildEngine() {}\nfunc callerA() { buildEngine() }\n"), 0o644)
	writeGodGraphFixture(t, repo)

	script, gnPath, _ := p2p3WriteFakeNode(t)
	p2p3SetupMCPFakeTools(t, script, gnPath)
	t.Setenv("FAKE_GITNEXUS_MODE", "graph_hit")
	srv := NewMCPServerV2("")

	text, isErr := srv.toolQuery(json.RawMessage(`{"repo_path":` + jsonQuote(repo) + `,"query_type":"find_refs","symbol":"buildEngine"}`))
	if isErr {
		t.Fatalf("find_refs failed: %s", text)
	}
	var m map[string]interface{}
	if err := json.Unmarshal([]byte(text), &m); err != nil {
		t.Fatal(err)
	}
	if m["isFallback"] != false || m["textMatches"] == nil || m["incoming"] == nil {
		t.Fatalf("MCP find_refs output missing expected fields: %s", text)
	}

	// god_nodes 走真实度数，支持 shard/language 过滤（过滤掉 ts 测试高权节点后 Go hub 排第一）
	text, isErr = srv.toolQuery(json.RawMessage(`{"repo_path":` + jsonQuote(repo) + `,"query_type":"god_nodes","top_n":5,"language":"go"}`))
	if isErr {
		t.Fatalf("god_nodes via MCP failed: %s", text)
	}
	m = map[string]interface{}{}
	if err := json.Unmarshal([]byte(text), &m); err != nil {
		t.Fatal(err)
	}
	if m["engine"] != "graphify_nollm" || m["top_nodes"] == nil || m["shardScope"] == nil {
		t.Fatalf("unexpected god_nodes payload: %s", text)
	}
	nodes := m["top_nodes"].([]interface{})
	if len(nodes) == 0 || nodes[0].(map[string]interface{})["label"] != "GoHub" {
		t.Fatalf("expected GoHub top after language=go filter, got %s", text)
	}
}

func jsonQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestUnifiedQueryImpactTarget(t *testing.T) {
	repo := t.TempDir()
	os.MkdirAll(filepath.Join(repo, "src"), 0o755)
	os.WriteFile(filepath.Join(repo, "src", "a.go"), []byte("package src\nfunc buildEngine() {}\n"), 0o644)
	t.Setenv("FAKE_GITNEXUS_MODE", "graph_hit")
	e, logPath := p2p3NewEngineWithFakeGitNexus(t, repo)
	t.Setenv("FAKE_ARGV_LOG", logPath)
	qr, err := e.UnifiedQuery("main", UnifiedQuery{QueryType: QueryImpact, Target: "buildEngine", Depth: 2})
	if err != nil {
		t.Fatalf("UnifiedQuery impact with target failed: %v", err)
	}
	if qr.QueryType != "impact" {
		t.Fatalf("expected QueryType impact, got %q", qr.QueryType)
	}
	raw, _ := os.ReadFile(logPath)
	if !strings.Contains(string(raw), "|impact|buildEngine|") || !strings.Contains(string(raw), "|--depth|2") {
		t.Fatalf("UnifiedQuery did not pass target/depth to gitnexus:\n%s", raw)
	}
}
