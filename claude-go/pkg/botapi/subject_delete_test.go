package botapi

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/anthropic/claude-go/pkg/botcontract"
)

func TestDeleteSubjectEndpointUserIsolationAndCancelRuns(t *testing.T) {
	env := newTestEnv(t, nil)
	ctx := context.Background()
	const u1, u2 = "user_del_a", "user_del_b"

	for _, uid := range []string{u1, u2} {
		if err := env.st.UpsertSubjectSpec(ctx, uid, botcontract.Subject{
			Key: "shared_card_key", Kind: botcontract.KindBot, Name: "同事卡", SessionID: "bot_sess_shared",
		}); err != nil {
			t.Fatal(err)
		}
		for _, st := range []string{botcontract.RunStateQueued, botcontract.RunStateRunning, botcontract.RunStateCompleted} {
			rid := "run_" + string(st) + "_" + uid
			if err := env.st.CreateRun(ctx, uid, &botcontract.Run{
				ID: rid, SubjectKey: "shared_card_key", SessionID: "bot_sess_shared", State: st, Prompt: "任务", CreatedAt: "2026-12-23T00:00:00Z",
			}); err != nil {
				t.Fatal(err)
			}
		}
	}

	// u2 先 DELETE 自己的同名 key，绝不影响 u1
	recU2 := doSigned(t, env.srv, http.MethodDelete, "/api/bot/subjects/shared_card_key", u2, nil)
	if recU2.Code != http.StatusOK {
		t.Fatalf("u2 delete status=%d body=%s", recU2.Code, recU2.Body.String())
	}
	var resp2 map[string]any
	_ = json.Unmarshal(recU2.Body.Bytes(), &resp2)
	if resp2["ok"] != true || resp2["deleted"] != true || resp2["key"] != "shared_card_key" {
		t.Fatalf("unexpected delete response: %v", resp2)
	}

	subs1, _ := env.st.ListSubjects(ctx, u1)
	subs2, _ := env.st.ListSubjects(ctx, u2)
	if len(subs1) != 1 || len(subs2) != 0 {
		t.Fatalf("user isolation broken: u1=%d u2=%d", len(subs1), len(subs2))
	}

	// u2 的 completed run 未被改动；u1 的全部 run 也仍未被改动（还没删 u1）
	runs2, _ := env.st.ListRuns(ctx, u2, "shared_card_key", nil, 10)
	for _, r := range runs2 {
		if r.ID == "run_"+string(botcontract.RunStateCompleted)+"_"+u2 {
			if r.State != botcontract.RunStateCompleted {
				t.Fatalf("u2 completed run should stay completed: %+v", r)
			}
		} else if r.State != botcontract.RunStateCancelled {
			t.Fatalf("u2 active run must be cancelled on delete: %+v", r)
		}
	}
	runs1, _ := env.st.ListRuns(ctx, u1, "shared_card_key", nil, 10)
	for _, r := range runs1 {
		if r.State == botcontract.RunStateCancelled {
			t.Fatalf("u1 runs must not be cancelled by u2 delete: %+v", r)
		}
	}

	// u1 删除：queued / running run 被标 cancelled，completed 保持 completed，subject 行删除
	recU1 := doSigned(t, env.srv, http.MethodDelete, "/api/bot/subjects/shared_card_key", u1, nil)
	if recU1.Code != http.StatusOK {
		t.Fatalf("u1 delete status=%d body=%s", recU1.Code, recU1.Body.String())
	}
	subs1After, _ := env.st.ListSubjects(ctx, u1)
	if len(subs1After) != 0 {
		t.Fatalf("u1 subject should be gone, got %+v", subs1After)
	}
	runs1After, _ := env.st.ListRuns(ctx, u1, "shared_card_key", nil, 10)
	for _, r := range runs1After {
		if r.ID == "run_"+string(botcontract.RunStateCompleted)+"_"+u1 {
			if r.State != botcontract.RunStateCompleted {
				t.Fatalf("completed run state changed: %s", r.State)
			}
		} else if r.State != botcontract.RunStateCancelled {
			t.Fatalf("active run %s state = %s, want cancelled", r.ID, r.State)
		}
	}
}
