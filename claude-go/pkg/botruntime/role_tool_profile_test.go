package botruntime

import (
	"testing"

	"github.com/anthropic/claude-go/pkg/agent"
	"github.com/anthropic/claude-go/pkg/asset"
	"github.com/anthropic/claude-go/pkg/botcontract"
)

func withTestAgentCatalog(t *testing.T, assets ...*asset.Asset) {
	t.Helper()
	old := agent.AgentCatalog()
	s := asset.NewSet()
	for _, a := range assets {
		s.Add(a)
	}
	agent.SetAgentCatalog(s)
	t.Cleanup(func() { agent.SetAgentCatalog(old) })
}

func testAgentAsset(name, profile, status string) *asset.Asset {
	return &asset.Asset{
		Kind:   asset.KindAgent,
		Name:   name,
		Status: status,
		FM:     asset.Frontmatter{Values: map[string]string{"tool-profile": profile}},
	}
}

func TestResolveEffectiveRoleToolProfilePrecedence(t *testing.T) {
	withTestAgentCatalog(t,
		testAgentAsset("research-scout", "research", "active"),
		testAgentAsset("archived-agent", "research", "archived"),
		testAgentAsset("bad-agent", "not-a-profile", "active"),
	)

	cases := []struct {
		name        string
		explicit    string
		explicitAll []string
		agent       string
		inherited   string
		inheritedAl []string
		want        string
	}{
		{"explicit profile wins over asset and inherited", "analysis", nil, "research-scout", "coding", nil, "analysis"},
		{"explicit web allowlist infers research", "", []string{"Read", "WebSearch"}, "", "coding", nil, "research"},
		{"explicit non-web allowlist stays coding", "", []string{"Read", "Glob"}, "", "", nil, "coding"},
		{"asset research overrides legacy coding", "", nil, "research-scout", "coding", nil, "research"},
		{"asset research overrides empty inherited", "", nil, "research-scout", "", nil, "research"},
		{"non-coding inherited profile beats asset", "", nil, "research-scout", "analysis", nil, "analysis"},
		{"archived asset ignored", "", nil, "archived-agent", "coding", nil, "coding"},
		{"invalid asset profile ignored", "", nil, "bad-agent", "coding", nil, "coding"},
		{"unknown agent preserves inherited", "", nil, "evolution-officer", "coding", nil, "coding"},
		{"unbound agent preserved empty->coding", "", nil, "", "", nil, "coding"},
		{"inherited allowlist inferred when no profile", "", nil, "", "", []string{"WebFetch"}, "research"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveEffectiveRoleToolProfile(tc.explicit, tc.explicitAll, tc.agent, tc.inherited, tc.inheritedAl)
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestBuildFixedRoleSpecFromMetaUsesActiveAssetProfile(t *testing.T) {
	withTestAgentCatalog(t, testAgentAsset("research-scout", "research", "active"))
	rt := &Runtime{}
	meta := &roleMetaRow{
		SubjectKey:    "subj_research",
		ExecutorType:  "claude_native",
		AgentName:     "research-scout",
		ToolProfile:   "coding",
		SessionPolicy: "reuse_role_session",
		PermMode:      "bypass",
	}
	sp := rt.buildFixedRoleSpecFromMeta("sess_research", botcontract.Subject{}, meta, "subj_research", "/tmp")
	if sp.ToolProfile != "research" {
		t.Fatalf("spec.ToolProfile = %q, want research", sp.ToolProfile)
	}
	if sp.AgentName != "research-scout" {
		t.Fatalf("spec.AgentName = %q, want research-scout", sp.AgentName)
	}
}
