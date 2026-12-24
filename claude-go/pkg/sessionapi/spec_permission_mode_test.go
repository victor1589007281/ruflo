package sessionapi

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"
)

func TestSpecHashPermissionModeBackwardCompatible(t *testing.T) {
	allowed := []string{"Bash", "Read"}
	sp := Spec{
		ID: "sess-1", Name: "demo", SystemPrompt: "hi", Cwd: "/tmp/ws",
		ModelAlias: "kimi:k3.2-flash", ToolProfile: "coding",
		AllowedTools: &allowed, MaxRunTokens: 1234, App: "webapp", AppRef: "ref",
	}
	// 旧版 (未引入 PermissionMode) 的 8 字段投影必须逐字节一致。
	legacyJSON, err := json.Marshal(struct {
		SystemPrompt string    `json:"systemPrompt"`
		Cwd          string    `json:"cwd"`
		ModelAlias   string    `json:"modelAlias"`
		ToolProfile  string    `json:"toolProfile"`
		AllowedTools *[]string `json:"allowedTools"`
		MaxRunTokens int       `json:"maxRunTokens"`
		App          string    `json:"app"`
		AppRef       string    `json:"appRef"`
	}{sp.SystemPrompt, sp.Cwd, sp.ModelAlias, sp.ToolProfile, sp.AllowedTools, sp.MaxRunTokens, sp.App, sp.AppRef})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(legacyJSON)
	wantLegacy := hex.EncodeToString(sum[:])
	if got := SpecHash(sp); got != wantLegacy {
		t.Fatalf("空 PermissionMode 改变了旧 Spec hash: got %s want %s", got, wantLegacy)
	}

	sp.PermissionMode = "bypass"
	gotBypass := SpecHash(sp)
	if gotBypass == wantLegacy || gotBypass == "" {
		t.Fatalf("PermissionMode=bypass 应产生不同 hash, got %s", gotBypass)
	}
	sp2 := sp
	sp2.ID = "other-id"
	if SpecHash(sp2) != gotBypass {
		t.Fatalf("PermissionMode 下 ID 仍不应参与 hash")
	}
}
