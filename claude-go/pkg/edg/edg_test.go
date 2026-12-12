package edg_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anthropic/claude-go/pkg/edg"
	"github.com/anthropic/claude-go/pkg/tool"
	"github.com/anthropic/claude-go/pkg/tool/builtin"
	"github.com/anthropic/claude-go/pkg/types"
)

func testRegistry() *tool.Registry {
	reg := tool.NewRegistry()
	reg.Register(builtin.NewBashTool())
	reg.Register(builtin.NewFileReadTool())
	reg.Register(builtin.NewFileWriteTool())
	reg.Register(builtin.NewFileEditTool())
	return reg
}

func graph(t *testing.T, nodes string) *edg.Graph {
	t.Helper()
	g, err := edg.ParseGraph(json.RawMessage(nodes))
	if err != nil {
		t.Fatalf("ParseGraph: %v", err)
	}
	return g
}

func TestConfigForRole(t *testing.T) {
	off := edg.Config{}
	if off.ForRole("researcher") {
		t.Fatal("零值配置必须关闭")
	}
	all := edg.Config{Enabled: true}
	if !all.ForRole("researcher") {
		t.Fatal("roles 为空应覆盖全部角色")
	}
	limited := edg.Config{Enabled: true, Roles: []string{"Researcher"}}
	if !limited.ForRole("researcher") {
		t.Fatal("角色匹配应忽略大小写")
	}
	if limited.ForRole("ops") {
		t.Fatal("未列出的角色不应开启")
	}
}

func TestParseGraphTopLevelArray(t *testing.T) {
	g, err := edg.ParseGraph(json.RawMessage(`[{"id":"a","action":"Bash","literal_args":{"command":"ls"}}]`))
	if err != nil {
		t.Fatalf("顶层数组应被接受: %v", err)
	}
	if len(g.Nodes) != 1 || g.Nodes[0].ID != "a" {
		t.Fatalf("解析结果不对: %+v", g.Nodes)
	}
}

func TestValidateAcceptsReadOnlyChain(t *testing.T) {
	cwd := t.TempDir()
	g := graph(t, `{"nodes":[
		{"id":"a","action":"Bash","literal_args":{"command":"ls"}},
		{"id":"b","action":"Read","literal_args":{"file_path":"`+cwd+`/x"},"predecessors":["a"],
		 "guards":[{"type":"return_code","node":"a","equals":0}]}
	]}`)
	if err := edg.Validate(g, testRegistry(), cwd); err != nil {
		t.Fatalf("合法图被拒: %v", err)
	}
}

func TestValidateRejects(t *testing.T) {
	cwd := t.TempDir()
	cases := []struct {
		name  string
		nodes string
		want  string
	}{
		{"未知工具", `{"nodes":[{"id":"a","action":"Nope","literal_args":{}}]}`, "未知工具"},
		{"非只读写命令", `{"nodes":[{"id":"a","action":"Bash","literal_args":{"command":"rm -rf /tmp/x"}}]}`, "不是只读"},
		{"运行时引用", `{"nodes":[{"id":"a","action":"Bash","literal_args":{"command":"cat ${PREV}"}}]}`, "字面闭合"},
		{"引用键", `{"nodes":[{"id":"a","action":"Bash","literal_args":{"command":"ls","$from":"a"}}]}`, "字面闭合"},
		{"环", `{"nodes":[
			{"id":"a","action":"Bash","literal_args":{"command":"ls"},"predecessors":["b"]},
			{"id":"b","action":"Bash","literal_args":{"command":"ls"},"predecessors":["a"]}]}`, "环"},
		{"前驱不存在", `{"nodes":[{"id":"a","action":"Bash","literal_args":{"command":"ls"},"predecessors":["z"]}]}`, "不存在"},
		{"两个写", `{"nodes":[
			{"id":"a","action":"Write","literal_args":{"path":"` + cwd + `/a.txt","content":"x"}},
			{"id":"b","action":"Write","literal_args":{"path":"` + cwd + `/b.txt","content":"y"}}]}`, "最多允许一个"},
		{"写不是终点", `{"nodes":[
			{"id":"a","action":"Write","literal_args":{"path":"` + cwd + `/a.txt","content":"x"}},
			{"id":"b","action":"Bash","literal_args":{"command":"ls"},"predecessors":["a"]}]}`, "最后一个节点"},
		{"写出工作区", `{"nodes":[{"id":"a","action":"Write","literal_args":{"path":"/tmp/outside.txt","content":"x"}}]}`, "不在工作区"},
		{"写.git", `{"nodes":[{"id":"a","action":"Write","literal_args":{"path":"` + cwd + `/.git/config","content":"x"}}]}`, "受保护"},
		{"守卫缺 equals", `{"nodes":[{"id":"a","action":"Bash","literal_args":{"command":"ls"},"guards":[{"type":"return_code"}]}]}`, "缺少 equals"},
		{"守卫读非前驱", `{"nodes":[
			{"id":"a","action":"Bash","literal_args":{"command":"ls"}},
			{"id":"b","action":"Bash","literal_args":{"command":"ls"}},
			{"id":"c","action":"Bash","literal_args":{"command":"ls"},"predecessors":["a"],"guards":[{"type":"stderr_empty","node":"b"}]}]}`, "直接前驱"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := edg.Validate(graph(t, tc.nodes), testRegistry(), cwd)
			if err == nil {
				t.Fatalf("应被拒绝")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("错误信息 %q 不含 %q", err, tc.want)
			}
		})
	}
}

func TestValidateMaxNodes(t *testing.T) {
	cwd := t.TempDir()
	var nodes []string
	for i := 0; i < 9; i++ {
		nodes = append(nodes, `{"id":"n`+string(rune('a'+i))+`","action":"Bash","literal_args":{"command":"ls"}}`)
	}
	err := edg.Validate(graph(t, `{"nodes":[`+strings.Join(nodes, ",")+`]}`), testRegistry(), cwd)
	if err == nil || !strings.Contains(err.Error(), "上限") {
		t.Fatalf("9 个节点应被拒绝, got %v", err)
	}
}

func TestEligibleAndGuards(t *testing.T) {
	cwd := t.TempDir()
	g := graph(t, `{"nodes":[
		{"id":"a","action":"Bash","literal_args":{"command":"ls"}},
		{"id":"b","action":"Bash","literal_args":{"command":"pwd"},"predecessors":["a"],
		 "guards":[{"type":"return_code","node":"a","equals":0}]},
		{"id":"c","action":"Bash","literal_args":{"command":"wc -l x"},"predecessors":["a"],
		 "guards":[{"type":"return_code","node":"a","equals":1}]}
	]}`)
	if err := edg.Validate(g, testRegistry(), cwd); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	st := edg.NewRunState(g)

	got := edg.Eligible(st, cwd)
	if len(got) != 1 || got[0].ID != "a" {
		t.Fatalf("初始应只有 a 可执行, got %+v", got)
	}

	zero := 0
	st.MarkDone("a", &types.ToolReceipt{Tool: "Bash", ExitCode: &zero})
	got = edg.Eligible(st, cwd)
	if len(got) != 1 || got[0].ID != "b" {
		t.Fatalf("return_code=0 后应只有 b, got %+v", got)
	}

	one := 1
	st.MarkDone("a", &types.ToolReceipt{Tool: "Bash", ExitCode: &one})
	got = edg.Eligible(st, cwd)
	if len(got) != 1 || got[0].ID != "c" {
		t.Fatalf("return_code=1 后应只有 c, got %+v", got)
	}
}

func TestValidateRejectsRuntimeDeadShapes(t *testing.T) {
	cwd := t.TempDir()
	cases := []struct{ name, nodes, want string }{
		{"多根", `{"nodes":[{"id":"a","action":"Bash","literal_args":{"command":"ls"}},{"id":"b","action":"Bash","literal_args":{"command":"pwd"}}]}`, "恰好有一个根"},
		{"不可证明互斥", `{"nodes":[{"id":"a","action":"Bash","literal_args":{"command":"ls"}},{"id":"b","action":"Bash","literal_args":{"command":"pwd"},"predecessors":["a"]},{"id":"c","action":"Bash","literal_args":{"command":"pwd"},"predecessors":["a"]}]}`, "无法证明分支互斥"},
		{"同一退出码分支", `{"nodes":[{"id":"a","action":"Bash","literal_args":{"command":"ls"}},{"id":"b","action":"Bash","literal_args":{"command":"pwd"},"predecessors":["a"],"guards":[{"type":"return_code","node":"a","equals":0}]},{"id":"c","action":"Bash","literal_args":{"command":"pwd"},"predecessors":["a"],"guards":[{"type":"return_code","node":"a","equals":0}]}]}`, "相同 return_code=0"},
		{"汇合", `{"nodes":[{"id":"a","action":"Bash","literal_args":{"command":"ls"}},{"id":"b","action":"Bash","literal_args":{"command":"pwd"},"predecessors":["a"],"guards":[{"type":"return_code","node":"a","equals":0}]},{"id":"c","action":"Bash","literal_args":{"command":"pwd"},"predecessors":["a"],"guards":[{"type":"return_code","node":"a","equals":1}]},{"id":"d","action":"Bash","literal_args":{"command":"pwd"},"predecessors":["b","c"]}]}`, "多个前驱"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := edg.Validate(graph(t, tc.nodes), testRegistry(), cwd)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("应拒绝运行期必死图 (%s), got %v", tc.want, err)
			}
		})
	}
}

func TestFailedPredecessorIsNotSuccess(t *testing.T) {
	cwd := t.TempDir()
	g := graph(t, `{"nodes":[{"id":"a","action":"Bash","literal_args":{"command":"false"}},{"id":"b","action":"Bash","literal_args":{"command":"echo no"},"predecessors":["a"]}]}`)
	st := edg.NewRunState(g)
	one := 1
	ok, reason := st.MarkResult("a", &types.ToolReceipt{Tool: "Bash", ExitCode: &one, IsError: true}, true)
	if ok || reason != "tool_error" {
		t.Fatalf("失败节点状态错误: ok=%v reason=%s", ok, reason)
	}
	if got := edg.Eligible(st, cwd); len(got) != 0 {
		t.Fatalf("失败前驱不能放行后继: %+v", got)
	}
}

func TestGuardStdoutAndSelf(t *testing.T) {
	cwd := t.TempDir()
	g := graph(t, `{"nodes":[
		{"id":"a","action":"Bash","literal_args":{"command":"ls"},
		 "guards":[{"type":"stdout_contains","contains":"ok"},{"type":"stderr_empty"}]}
	]}`)
	a := &g.Nodes[0]

	zero := 0
	good := &types.ToolReceipt{Tool: "Bash", ExitCode: &zero, Stdout: "all ok\n", Stderr: ""}
	if !edg.SelfGuardsPassed(a, good, cwd) {
		t.Fatal("自指守卫应通过")
	}
	bad := &types.ToolReceipt{Tool: "Bash", ExitCode: &zero, Stdout: "nope", Stderr: "boom"}
	if edg.SelfGuardsPassed(a, bad, cwd) {
		t.Fatal("自指守卫应失败")
	}
}

func TestGuardStdoutEqualsTrimsNewline(t *testing.T) {
	cwd := t.TempDir()
	g := graph(t, `{"nodes":[{"id":"a","action":"Bash","literal_args":{"command":"echo clean"},
		"guards":[{"type":"stdout_equals","value":"clean"}]}]}`)
	a := &g.Nodes[0]
	if !edg.SelfGuardsPassed(a, &types.ToolReceipt{Stdout: "clean\n"}, cwd) {
		t.Fatal("尾部换行不应导致失败")
	}
}

func TestCheckWritePath(t *testing.T) {
	cwd := t.TempDir()
	if err := edg.CheckWritePath(filepath.Join(cwd, "out.txt"), cwd); err != nil {
		t.Fatalf("工作区内路径应通过: %v", err)
	}
	if err := edg.CheckWritePath(filepath.Join(cwd, "..", "out.txt"), cwd); err == nil {
		t.Fatal("工作区外应被拒")
	}
	if err := edg.CheckWritePath(filepath.Join(cwd, ".git", "HEAD"), cwd); err == nil {
		t.Fatal(".git 应被拒")
	}
}

func TestCheckWritePathRejectsSymlinkEscape(t *testing.T) {
	cwd := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(cwd, "out.txt")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if err := edg.CheckWritePath(link, cwd); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("工作区内 symlink 指向外部应被拒, got %v", err)
	}
	inside := filepath.Join(cwd, "real.txt")
	if err := os.WriteFile(inside, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	insideLink := filepath.Join(cwd, "alias.txt")
	if err := os.Symlink(inside, insideLink); err != nil {
		t.Fatal(err)
	}
	if err := edg.CheckWritePath(insideLink, cwd); err != nil {
		t.Fatalf("指向工作区内部的 symlink 应允许: %v", err)
	}
}

func TestCapturePreImageRejectsOversize(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "large.txt")
	if err := os.WriteFile(p, []byte("12345"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_GO_EDG_PREIMAGE_MAX_BYTES", "4")
	if _, err := edg.CapturePreImage(p); err == nil || !strings.Contains(err.Error(), "单文件上限") {
		t.Fatalf("超过 pre-image 上限应拒绝写入, got %v", err)
	}
}

func TestCapturePreImage(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "f.txt")
	if err := os.WriteFile(p, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	pi, err := edg.CapturePreImage(p)
	if err != nil {
		t.Fatal(err)
	}
	if !pi.Exists || pi.SHA256 == "" || pi.Backup == "" {
		t.Fatalf("pre-image 不完整: %+v", pi)
	}
	backup, err := os.ReadFile(pi.Backup)
	if err != nil || string(backup) != "hello" {
		t.Fatalf("备份内容不对: %q err=%v", backup, err)
	}

	missing, err := edg.CapturePreImage(filepath.Join(dir, "new.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if missing.Exists {
		t.Fatal("不存在的文件应标记 Exists=false")
	}
}

// 会话策略在提交时生效: 白名单外的 action 整图拒收, 而不是留到执行时
// 静默 abstain (模型会以为计划已受理)。
func TestValidateWithPolicyRejectsDisallowedAction(t *testing.T) {
	cwd := t.TempDir()
	g := graph(t, `{"nodes":[
		{"id":"a","action":"Bash","literal_args":{"command":"ls"}},
		{"id":"b","action":"Read","literal_args":{"file_path":"`+cwd+`/x"},"predecessors":["a"]}
	]}`)
	err := edg.ValidateWithPolicy(g, testRegistry(), cwd, func(action string) bool {
		return action == builtin.FileReadToolName
	})
	if err == nil || !strings.Contains(err.Error(), "不在本会话可用范围内") {
		t.Fatalf("白名单外的 Bash 节点应被拒, 实际: %v", err)
	}
	// 传 nil = 不额外限制, 与 Validate 等价。
	if err := edg.ValidateWithPolicy(g, testRegistry(), cwd, nil); err != nil {
		t.Fatalf("nil 策略不应拒收: %v", err)
	}
}
