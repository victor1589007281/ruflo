package prompt

import (
	"strings"
	"testing"

	"github.com/anthropic/claude-go/pkg/tool"
)

func TestSystemPrompt_CustomBranchHasEnvironmentCWD(t *testing.T) {
	m := NewManager("/tmp/my-workspace")
	m.CustomPrompt = "自定义人设"
	segs := m.BuildEffectiveSystemPrompt(tool.NewRegistry())
	joined := strings.Join(segs, "\n")
	if !strings.Contains(joined, "<environment>") || !strings.Contains(joined, "Working Directory: /tmp/my-workspace") {
		t.Fatalf("CustomPrompt 分支必须包含带 Working Directory 的环境块: %s", joined)
	}
	if segs[0] != m.CustomPrompt {
		t.Fatalf("人设仍应保持第一段, got %q", segs[0])
	}

	// AgentPrompt 与 CoordinatorPrompt 分支同样带 cwd
	m2 := NewManager("/tmp/agent-ws")
	m2.AgentPrompt = "agent 人设"
	if j := strings.Join(m2.BuildEffectiveSystemPrompt(tool.NewRegistry()), "\n"); !strings.Contains(j, "Working Directory: /tmp/agent-ws") {
		t.Fatalf("AgentPrompt 分支缺 Working Directory: %s", j)
	}
}

func TestSystemPrompt_DisableSkillListingOmitsCatalog(t *testing.T) {
	m := NewManager("/tmp")
	m.CustomPrompt = "人设"
	m.SkillListing = "<available_skills summary=\"short\">\n- a-skill: 测试技能\n</available_skills>"
	m.DisableSkillListing = true
	j := strings.Join(m.BuildEffectiveSystemPrompt(tool.NewRegistry()), "\n")
	if strings.Contains(j, "available_skills") {
		t.Fatalf("DisableSkillListing=true 不应注入技能清单: %s", j)
	}
	if !strings.Contains(j, "Working Directory: /tmp") {
		t.Fatalf("关闭技能清单不应连带关掉环境块: %s", j)
	}
}
