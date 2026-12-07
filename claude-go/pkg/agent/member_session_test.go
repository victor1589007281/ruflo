// member_session_test.go — team.json 与成员 transcript 的关联验收。
//
// 判据落在**磁盘**上: runAgent 跑完一次成员执行后, team.json 里必须留下
// 一条 memberSessions, 带着 runner 回传的 sessionId / 阶段名 / 状态;
// 同时 factory 拿到的 ctx 必须携带 <teamDir>/members 这个落盘目录。
//
// 为什么不能只测字段: 诊断侧 (webapp cgruns.ts) 是拿 team.json 的 sessionId
// 去 <teamDir>/members/<sessionId>.jsonl 找文件的。任何一环断开 (目录没传下去、
// sessionId 没回填、persist 没写) 都表现为"团队跑完了但诊断看不到成员轨迹",
// 而运行本身完全正常 —— 只有读磁盘才能发现。
package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// transcriptRunner 模拟一个支持落盘的 runner: 有 SessionID() 方法。
type transcriptRunner struct {
	sid   string
	calls int
}

func (r *transcriptRunner) Execute(ctx context.Context, prompt string) (string, error) {
	r.calls++
	// 需要 > 100 字符通过 validateAgentOutput 的基本产出检查, 且不含空转措辞。
	return strings.Repeat("实现细节与验证结论, 包含可复核的证据。", 10), nil
}

func (r *transcriptRunner) SessionID() string { return r.sid }

// wrappedRunner 模拟放置感知工厂包出来的 runtimeRunner: 它不实现 SessionIDProvider,
// 内层 runner 用 ctx 下发的 id 落盘。团队层必须自己记住这个 id 并写进 team.json,
// 否则诊断侧拿不到任何链接 (线上 k8s 控制面走的正是这条路径)。
type wrappedRunner struct {
	gotDir string
	gotID  string
}

func (r *wrappedRunner) Execute(ctx context.Context, prompt string) (string, error) {
	r.gotDir = MemberTranscriptDirFromContext(ctx)
	r.gotID = MemberSessionIDFromContext(ctx)
	return strings.Repeat("实现细节与验证结论, 包含可复核的证据。", 10), nil
}

func TestMemberSessionUsesDispatchedIDForWrappedRunners(t *testing.T) {
	dir := t.TempDir()
	runner := &wrappedRunner{}
	we := &WorkflowExecutor{
		factory: func(ctx context.Context, role, systemPrompt string) (AgentRunner, error) {
			return runner, nil
		},
		notify: func(_, _ string) {},
	}
	team := &ProductionTeam{
		Name:     "t",
		Workflow: "pipeline",
		dataDir:  dir,
		Agents:   map[string]*BGAgent{"coder": {Name: "coder", Role: "coder"}},
	}

	sr := we.runAgent(withStage(context.Background(), "implement"), "coder", "做 {objective}", team)
	if sr.Status != TaskCompleted {
		t.Fatalf("阶段未完成: %+v", sr)
	}
	if runner.gotID == "" {
		t.Fatal("factory/Execute ctx 里没有 transcript 会话 id —— 内层 runner 只能自行发号, 外层必然链接不上")
	}
	if sr.SessionID != runner.gotID {
		t.Fatalf("StageResult.SessionID = %q, 期望与 ctx 下发的 %q 一致", sr.SessionID, runner.gotID)
	}

	raw, err := os.ReadFile(filepath.Join(dir, "team.json"))
	if err != nil {
		t.Fatalf("team.json 没写出来: %v", err)
	}
	var onDisk struct {
		MemberSessions []MemberSession `json:"memberSessions"`
	}
	if err := json.Unmarshal(raw, &onDisk); err != nil {
		t.Fatalf("team.json 解析失败: %v", err)
	}
	if len(onDisk.MemberSessions) != 1 || onDisk.MemberSessions[0].SessionID != runner.gotID {
		t.Fatalf("memberSessions 未记录下发 id: %s", raw)
	}
}

func TestMemberSessionLinksTranscript(t *testing.T) {
	dir := t.TempDir()
	runner := &transcriptRunner{sid: "sid-abc123"}

	var gotDir string
	we := &WorkflowExecutor{
		factory: func(ctx context.Context, role, systemPrompt string) (AgentRunner, error) {
			gotDir = MemberTranscriptDirFromContext(ctx)
			return runner, nil
		},
		notify: func(_, _ string) {},
	}
	team := &ProductionTeam{
		Name:     "t",
		Workflow: "pipeline",
		dataDir:  dir,
		Agents: map[string]*BGAgent{
			"coder": {Name: "coder", Role: "coder"},
		},
	}

	sr := we.runAgent(withStage(context.Background(), "implement"), "coder", "做 {objective}", team)
	if sr.Status != TaskCompleted {
		t.Fatalf("阶段未完成: %+v", sr)
	}
	if sr.SessionID != "sid-abc123" {
		t.Fatalf("StageResult.SessionID = %q, 期望 runner 回传的 sid-abc123", sr.SessionID)
	}
	wantDir := filepath.Join(dir, "members")
	if gotDir != wantDir {
		t.Fatalf("factory ctx 里的 transcript 目录 = %q, 期望 %q —— 目录没传下去, 成员文件会落到别处",
			gotDir, wantDir)
	}

	// 读取真源: 磁盘上的 team.json, 不是内存里的 team 结构。
	raw, err := os.ReadFile(filepath.Join(dir, "team.json"))
	if err != nil {
		t.Fatalf("team.json 没写出来: %v", err)
	}
	var onDisk struct {
		MemberSessions []MemberSession     `json:"memberSessions"`
		Agents         map[string]*BGAgent `json:"agents"`
	}
	if err := json.Unmarshal(raw, &onDisk); err != nil {
		t.Fatalf("team.json 解析失败: %v", err)
	}
	if len(onDisk.MemberSessions) != 1 {
		t.Fatalf("memberSessions 条数 = %d, 期望 1: %s", len(onDisk.MemberSessions), raw)
	}
	m := onDisk.MemberSessions[0]
	if m.SessionID != "sid-abc123" {
		t.Fatalf("MemberSession.SessionID = %q, 诊断侧会按它找不到 members/<sid>.jsonl", m.SessionID)
	}
	if m.Role != "coder" || m.Stage != "implement" {
		t.Fatalf("MemberSession 角色/阶段 = %q/%q, 期望 coder/implement", m.Role, m.Stage)
	}
	if m.Status != string(TaskCompleted) {
		t.Fatalf("MemberSession.Status = %q, 期望 completed", m.Status)
	}
	if m.OutputChars <= 0 {
		t.Fatalf("MemberSession.OutputChars = %d, 应当记录产出规模", m.OutputChars)
	}
	if ag := onDisk.Agents["coder"]; ag == nil || ag.SessionID != "sid-abc123" {
		t.Fatalf("agent.sessionId 未回填: %+v", ag)
	}
}
