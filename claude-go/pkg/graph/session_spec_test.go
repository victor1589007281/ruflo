package graph

import (
	"encoding/json"
	"strings"
	"testing"
)

func sessionNodeSpec(sb *SessionBinding, suspend *SuspendSpec, kind NodeKind) NodeSpec {
	if kind == "" {
		kind = NodeKindAgent
	}
	return NodeSpec{
		ID: "s", Kind: kind,
		Agent:   AgentSpec{Role: "worker", Session: sb},
		Suspend: suspend,
	}
}

func validateSessionNode(sb *SessionBinding, suspend *SuspendSpec, kind NodeKind) error {
	return GraphSpec{Name: "session", Nodes: []NodeSpec{sessionNodeSpec(sb, suspend, kind)}}.Validate()
}

func TestValidateSessionBindingAccepts(t *testing.T) {
	longID := "a" + strings.Repeat("b", 63) // 64 chars
	cases := []struct {
		name    string
		sb      *SessionBinding
		suspend *SuspendSpec
		kind    NodeKind
	}{
		{"minimal-template", &SessionBinding{Template: "verify.reviewer"}, nil, NodeKindAgent},
		{"explicit-fail-fast-none", &SessionBinding{
			ID: "verify-reviewer", Template: "t", Scope: "global",
			OnMissing: "fail", Wait: "fail_fast", Decision: "none",
		}, nil, NodeKindAgent},
		{"scope-change-default", &SessionBinding{Template: "t", Scope: "change"}, nil, NodeKindAgent},
		{"scope-run", &SessionBinding{Template: "t", Scope: "run"}, nil, NodeKindAgent},
		{"on-missing-create", &SessionBinding{Template: "t", OnMissing: "create"}, nil, NodeKindAgent},
		{"retry-or-fail-with-suspend", &SessionBinding{
			Template: "t", Wait: "retry_or_fail", MaxWaitSec: 30,
			MaxBusyRetries: 2, MaxDecisionRounds: 5,
		}, &SuspendSpec{MaxRevives: 3}, NodeKindAgent},
		{"busy-retries-equal-suspend", &SessionBinding{
			Template: "t", Wait: "retry_or_fail", MaxBusyRetries: 5,
		}, &SuspendSpec{MaxRevives: 5}, NodeKindAgent},
		{"busy-retries-default-max-revives", &SessionBinding{
			Template: "t", Wait: "retry_or_fail", MaxBusyRetries: 3,
		}, &SuspendSpec{}, NodeKindAgent},
		{"decision-suspend", &SessionBinding{
			Template: "t", Decision: "suspend",
		}, &SuspendSpec{}, NodeKindAgent},
		{"decision-inject-no-suspend", &SessionBinding{
			Template: "t", Decision: "inject",
		}, nil, NodeKindAgent},
		{"ephemeral-run", &SessionBinding{
			Ephemeral: "run:{runId}", Template: "dev.coder", OnMissing: "create",
		}, nil, NodeKindAgent},
		{"fixed-id-pattern-64", &SessionBinding{ID: longID}, nil, NodeKindAgent},
		{"fixed-id-dot-underscore-hyphen", &SessionBinding{ID: "verify-reviewer.v1_x"}, nil, NodeKindAgent},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := validateSessionNode(tc.sb, tc.suspend, tc.kind); err != nil {
				t.Fatalf("应通过校验, 实得错误: %v", err)
			}
		})
	}
}

func TestValidateSessionBindingRejects(t *testing.T) {
	longID := "a" + strings.Repeat("b", 64) // 65 chars
	cases := []struct {
		name    string
		sb      *SessionBinding
		suspend *SuspendSpec
		kind    NodeKind
		wantSub string
	}{
		{"bad-scope", &SessionBinding{Template: "t", Scope: "team"}, nil, NodeKindAgent, "session.scope"},
		{"bad-on-missing", &SessionBinding{Template: "t", OnMissing: "ignore"}, nil, NodeKindAgent, "session.on_missing"},
		{"bad-wait", &SessionBinding{Template: "t", Wait: "retry"}, nil, NodeKindAgent, "session.wait"},
		{"bad-decision", &SessionBinding{Template: "t", Decision: "ask"}, nil, NodeKindAgent, "session.decision"},
		{"retry-or-fail-needs-suspend", &SessionBinding{Template: "t", Wait: "retry_or_fail"}, nil, NodeKindAgent, "suspend"},
		{"decision-suspend-needs-suspend", &SessionBinding{Template: "t", Decision: "suspend"}, nil, NodeKindAgent, "suspend"},
		{"decision-suspend-on-human", &SessionBinding{Template: "t", Decision: "suspend"}, nil, NodeKindHuman, "human"},
		{"empty-binding", &SessionBinding{}, nil, NodeKindAgent, "至少需要"},
		{"fixed-id-slash", &SessionBinding{ID: "bad/id"}, nil, NodeKindAgent, "session.id"},
		{"fixed-id-leading-dot", &SessionBinding{ID: ".hidden"}, nil, NodeKindAgent, "session.id"},
		{"fixed-id-too-long", &SessionBinding{ID: longID}, nil, NodeKindAgent, "session.id"},
		{"ephemeral-no-prefix", &SessionBinding{Ephemeral: "change:{key}"}, nil, NodeKindAgent, "ephemeral"},
		{"ephemeral-empty-suffix", &SessionBinding{Ephemeral: "run:"}, nil, NodeKindAgent, "ephemeral"},
		{"negative-max-wait", &SessionBinding{Template: "t", MaxWaitSec: -1}, nil, NodeKindAgent, "max_wait_sec"},
		{"negative-max-busy-retries", &SessionBinding{Template: "t", MaxBusyRetries: -1}, nil, NodeKindAgent, "max_busy_retries"},
		{"busy-retries-exceeds-explicit-suspend", &SessionBinding{
			Template: "t", Wait: "retry_or_fail", MaxBusyRetries: 3,
		}, &SuspendSpec{MaxRevives: 2}, NodeKindAgent, "max_busy_retries"},
		{"busy-retries-exceeds-default-suspend", &SessionBinding{
			Template: "t", Wait: "retry_or_fail", MaxBusyRetries: 4,
		}, &SuspendSpec{}, NodeKindAgent, "max_busy_retries"},
		{"negative-max-decision-rounds", &SessionBinding{Template: "t", MaxDecisionRounds: -1}, nil, NodeKindAgent, "max_decision_rounds"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateSessionNode(tc.sb, tc.suspend, tc.kind)
			if err == nil {
				t.Fatalf("应报错 (期望含 %q), 却通过校验", tc.wantSub)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("错误信息 = %q, 期望包含 %q", err.Error(), tc.wantSub)
			}
		})
	}
}

func TestValidateCommitSpecShape(t *testing.T) {
	valid := GraphSpec{Name: "commit", Nodes: []NodeSpec{{
		ID: "c", Kind: NodeKindAgent, Agent: AgentSpec{Role: "worker"},
		Commit: &CommitSpec{Branch: "main", Paths: []string{"a.go"}, MaxAttempts: 2},
	}}}
	if err := valid.Validate(); err != nil {
		t.Fatalf("合法 commit 声明不应报错: %v", err)
	}
	bad := GraphSpec{Name: "commit", Nodes: []NodeSpec{{
		ID: "c", Kind: NodeKindAgent, Agent: AgentSpec{Role: "worker"},
		Commit: &CommitSpec{MaxAttempts: -1},
	}}}
	if err := bad.Validate(); err == nil || !strings.Contains(err.Error(), "max_attempts") {
		t.Fatalf("负 max_attempts 应被拒, 实得: %v", err)
	}
}

func TestSessionAndCommitJSONOmittedWhenNil(t *testing.T) {
	agentJSON, err := json.Marshal(AgentSpec{Role: "worker"})
	if err != nil {
		t.Fatalf("marshal AgentSpec: %v", err)
	}
	if strings.Contains(string(agentJSON), "session") {
		t.Fatalf("nil Session 不应出现在 JSON: %s", agentJSON)
	}
	nodeJSON, err := json.Marshal(NodeSpec{ID: "a", Kind: NodeKindAgent, Agent: AgentSpec{Role: "worker"}})
	if err != nil {
		t.Fatalf("marshal NodeSpec: %v", err)
	}
	if strings.Contains(string(nodeJSON), "commit") {
		t.Fatalf("nil Commit 不应出现在 JSON: %s", nodeJSON)
	}
	withSession, err := json.Marshal(AgentSpec{Role: "worker", Session: &SessionBinding{Template: "t"}})
	if err != nil {
		t.Fatalf("marshal AgentSpec with session: %v", err)
	}
	if !strings.Contains(string(withSession), `"session"`) {
		t.Fatalf("非 nil Session 应出现在 JSON: %s", withSession)
	}
}
