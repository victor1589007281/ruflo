package botapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/anthropic/claude-go/pkg/botcontract"
)

type mergedFilterTestRuntime struct {
	*fakeRuntime
}

func (mergedFilterTestRuntime) FilterMergedSubjects(_ context.Context, _ string, subs []botcontract.Subject) []botcontract.Subject {
	out := make([]botcontract.Subject, 0, len(subs))
	for _, s := range subs {
		if s.Key == "subj_merged_src" {
			continue
		}
		out = append(out, s)
	}
	return out
}

func TestMCPListSubjectsFiltersMerged(t *testing.T) {
	tEnv := newTestEnv(t, func(d *Deps) {
		d.Runtime = mergedFilterTestRuntime{&fakeRuntime{}}
	})
	uid := "u_mcp_filter"
	ctx := context.Background()
	for _, sub := range []botcontract.Subject{
		{Key: "subj_wsc_keep", Name: "AI 运行质量官", Kind: botcontract.KindBot},
		{Key: "subj_merged_src", Name: "AI 运行质量日报", Kind: botcontract.KindBot},
	} {
		if err := tEnv.st.UpsertSubjectSpec(ctx, uid, sub); err != nil {
			t.Fatalf("UpsertSubjectSpec: %v", err)
		}
	}

	payload := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"bot_list_subjects","arguments":{}}}`
	rec := doSigned(t, tEnv.srv, http.MethodPost, "/api/bot/mcp", uid, []byte(payload))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if strings.Contains(body, "subj_merged_src") {
		t.Fatalf("merged source subject must not appear in bot_list_subjects: %s", body)
	}
	if !strings.Contains(body, "subj_wsc_keep") {
		t.Fatalf("canonical subject missing in bot_list_subjects: %s", body)
	}
	// 确认结果 JSON 结构有效（不破坏 MCP envelope）。
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal mcp response: %v", err)
	}
}
