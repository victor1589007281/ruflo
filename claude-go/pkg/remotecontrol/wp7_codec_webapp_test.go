package remotecontrol

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
)

func wp7FindFirstFrame(frames []map[string]any, typ string) map[string]any {
	for _, f := range frames {
		if f["type"] == typ {
			return f
		}
	}
	return nil
}

func wp7FindStreamDelta(frames []map[string]any, deltaType string) map[string]any {
	for _, f := range frames {
		if f["type"] != "stream_event" {
			continue
		}
		ev, _ := f["event"].(map[string]any)
		if ev == nil || ev["type"] != "content_block_delta" {
			continue
		}
		d, _ := ev["delta"].(map[string]any)
		if d != nil && d["type"] == deltaType {
			return d
		}
	}
	return nil
}

func TestWP7CodecWebappAllGoldenNoPanic(t *testing.T) {
	gf := wp7ReadGoldenFrames(t)
	tr := NewCodecWebappTranslator()
	for _, f := range gf.Frames {
		snap := wp7JSONRoundtripMap(t, f.Msg)
		out := tr.Translate(f.Msg)
		if !reflect.DeepEqual(snap, f.Msg) {
			t.Fatalf("Translate mutated input msg for seq %d: got %v want %v", f.Seq, f.Msg, snap)
		}
		for _, fr := range out {
			if fr["type"] == nil {
				t.Errorf("output frame missing type: %v", fr)
			}
			// 输出必须可 JSON 序列化。
			if _, err := json.Marshal(fr); err != nil {
				t.Errorf("output frame not JSON serializable: %v err=%v", fr, err)
			}
		}
	}
	for _, s := range gf.Synthetic {
		snap := wp7JSONRoundtripMap(t, s)
		out := tr.Translate(s)
		if len(out) == 0 {
			t.Errorf("synthetic frame %v produced no webapp frames", s)
		}
		if !reflect.DeepEqual(snap, s) {
			t.Errorf("Translate mutated synthetic input: got %v want %v", s, snap)
		}
	}

	// 未知 type 与 nil 不 panic。
	_ = tr.Translate(nil)
	unk := tr.Translate(map[string]any{"type": "totally_unknown_wp7_kind", "x": 1})
	if len(unk) != 1 || unk[0]["type"] != "rc_activity" {
		t.Fatalf("unknown type fallback = %v", unk)
	}
}

func TestWP7CodecWebappTextThinkingToolAndTurnDone(t *testing.T) {
	tr := NewCodecWebappTranslator()

	// turn_start → message_start + rc_activity{busy:true}。
	ts := tr.Translate(map[string]any{"type": "turn_start", "turnId": "t1", "model": "m-test"})
	if len(ts) < 2 || ts[0]["type"] != "stream_event" || ts[len(ts)-1]["type"] != "rc_activity" {
		t.Fatalf("turn_start frames = %v", ts)
	}

	// text_delta → content_block_delta.delta.type == "text_delta" 且 text 保留。
	td := tr.Translate(map[string]any{"type": "text_delta", "text": "你好世界"})
	d := wp7FindStreamDelta(td, "text_delta")
	if d == nil || d["text"] != "你好世界" {
		t.Fatalf("text_delta mapping = %v", td)
	}

	// thinking_delta → delta.type == "thinking_delta" 且 delta.thinking 为文本（字段名是 thinking）。
	th := tr.Translate(map[string]any{"type": "thinking_delta", "text": "思考一下"})
	thD := wp7FindStreamDelta(th, "thinking_delta")
	if thD == nil || thD["thinking"] != "思考一下" {
		t.Fatalf("thinking_delta mapping = %v", th)
	}
	if _, hasText := thD["text"]; hasText {
		t.Errorf("thinking_delta delta must use thinking key not text: %v", thD)
	}

	// tool_start 先关 thinking 块，再 tool_use content_block + input_json_delta + content_block_stop + assistant tool_use。
	tsTool := tr.Translate(map[string]any{
		"type": "tool_start", "toolUseId": "toolu_wp7_1", "name": "Bash",
		"input": map[string]any{"command": "echo hi"},
	})
	// thinking 块应被关闭。
	foundStopBeforeTool := false
	for _, fr := range tsTool {
		if fr["type"] == "stream_event" {
			ev := fr["event"].(map[string]any)
			if ev["type"] == "content_block_stop" {
				foundStopBeforeTool = true
			}
		}
	}
	if !foundStopBeforeTool {
		t.Fatalf("tool_start did not close open thinking block: %v", tsTool)
	}
	asst := wp7FindFirstFrame(tsTool, "assistant")
	if asst == nil {
		t.Fatalf("tool_start missing assistant frame: %v", tsTool)
	}
	msgObj := asst["message"].(map[string]any)
	contentArr := msgObj["content"].([]any)
	tu := contentArr[0].(map[string]any)
	if tu["type"] != "tool_use" || tu["id"] != "toolu_wp7_1" || tu["name"] != "Bash" {
		t.Fatalf("tool_use block mismatch: %v", tu)
	}
	inMap := tu["input"].(map[string]any)
	if inMap["command"] != "echo hi" {
		t.Fatalf("tool_use input mismatch: %v", tu)
	}

	// 后续同一 toolUseId 的 tool_delta 返回 nil（防重复拼接 input JSON）。
	if got := tr.Translate(map[string]any{
		"type": "tool_delta", "toolUseId": "toolu_wp7_1", "partialJson": `{"command":"echo hi"}`,
	}); len(got) != 0 {
		t.Fatalf("tool_delta after closed tool_start must return empty/nil, got %v", got)
	}

	// tool_done → user tool_result。
	tdone := tr.Translate(map[string]any{"type": "tool_done", "toolUseId": "toolu_wp7_1", "content": "hi\n", "isError": false})
	userFr := wp7FindFirstFrame(tdone, "user")
	if userFr == nil {
		t.Fatalf("tool_done missing user frame: %v", tdone)
	}
	uc := userFr["message"].(map[string]any)["content"].([]any)[0].(map[string]any)
	if uc["type"] != "tool_result" || uc["tool_use_id"] != "toolu_wp7_1" || uc["is_error"] != false {
		t.Fatalf("tool_result mismatch: %v", uc)
	}

	// assistant_message 累积文本，turn_done(completed) 非空 result + num_turns>=1 + subtype success。
	_ = tr.Translate(map[string]any{"type": "assistant_message", "turnId": "t2", "text": "完成的正文"})
	done := tr.Translate(map[string]any{"type": "turn_done", "turnId": "t2", "status": "completed"})
	res := wp7FindFirstFrame(done, "result")
	if res == nil {
		t.Fatalf("turn_done missing result frame: %v", done)
	}
	if res["result"] == nil || strings.TrimSpace(res["result"].(string)) == "" {
		t.Fatalf("turn_done result text empty: %v", res)
	}
	if res["num_turns"] == nil || res["num_turns"].(int) < 1 {
		t.Fatalf("turn_done num_turns < 1: %v", res)
	}
	if res["subtype"] != "success" || res["is_error"] != false {
		t.Fatalf("turn_done completed subtype/is_error wrong: %v", res)
	}

	// 无 text 的 turn_done 回退到 assistantText。
	_ = tr.Translate(map[string]any{"type": "assistant_message", "turnId": "t3", "text": "来自 assistant 累积"})
	done3 := tr.Translate(map[string]any{"type": "turn_done", "turnId": "t3", "numTurns": 0})
	res3 := wp7FindFirstFrame(done3, "result")
	if res3 == nil || res3["result"] != "来自 assistant 累积" || res3["num_turns"].(int) < 1 {
		t.Fatalf("turn_done fallback to assistantText failed: %v", res3)
	}

	// failed 且有 error：error 优先，is_error=true，subtype error_during_execution。
	doneFail := tr.Translate(map[string]any{"type": "turn_done", "turnId": "t4", "status": "failed", "error": "模型超时退出"})
	resFail := wp7FindFirstFrame(doneFail, "result")
	if resFail == nil || resFail["result"] != "模型超时退出" || resFail["is_error"] != true || resFail["subtype"] != "error_during_execution" {
		t.Fatalf("turn_done failed mapping wrong: %v", resFail)
	}
	// 完全空 failed 也保证 result 非空、num_turns>=1。
	doneFailEmpty := TranslateCanonicalToWebapp(map[string]any{"type": "turn_done", "status": "failed"})
	resFE := wp7FindFirstFrame(doneFailEmpty, "result")
	if resFE == nil || strings.TrimSpace(resFE["result"].(string)) == "" || resFE["num_turns"].(int) < 1 || resFE["is_error"] != true {
		t.Fatalf("turn_done failed empty fallback invalid: %v", resFE)
	}
	// cancelled 也走 error_during_execution 且非空。
	doneCancel := TranslateCanonicalToWebapp(map[string]any{"type": "turn_done", "status": "cancelled"})
	resC := wp7FindFirstFrame(doneCancel, "result")
	if resC == nil || resC["subtype"] != "error_during_execution" || strings.TrimSpace(resC["result"].(string)) == "" {
		t.Fatalf("turn_done cancelled mapping invalid: %v", resC)
	}
}

func TestWP7CodecWebappPermissionQuestionInterruptGapReset(t *testing.T) {
	// permission_request 下划线字段与 epoch ms created_at。
	expRaw := "2026-12-22T08:16:00Z"
	pOut := TranslateCanonicalToWebapp(map[string]any{
		"type": "permission_request", "id": "perm_1", "toolUseId": "tu_1", "toolName": "Bash",
		"input": map[string]any{"command": "ls"}, "reason": "确认", "createdAt": "2026-12-22T08:01:00Z", "expiresAt": expRaw,
	})
	pf := wp7FindFirstFrame(pOut, "permission_request")
	if pf == nil {
		t.Fatalf("missing permission_request frame: %v", pOut)
	}
	perm := pf["permission"].(map[string]any)
	if perm["id"] != "perm_1" || perm["tool_use_id"] != "tu_1" || perm["tool_name"] != "Bash" || perm["reason"] != "确认" {
		t.Fatalf("permission fields mismatch: %v", perm)
	}
	wantCreated, _ := time.Parse(time.RFC3339, "2026-12-22T08:01:00Z")
	if perm["created_at"] != wantCreated.UnixMilli() {
		t.Fatalf("created_at = %v want %d", perm["created_at"], wantCreated.UnixMilli())
	}
	if perm["expires_at"] != expRaw {
		t.Fatalf("expires_at original value lost: %v", perm["expires_at"])
	}

	pr := TranslateCanonicalToWebapp(map[string]any{"type": "permission_resolved", "id": "perm_1", "allow": true})
	prf := wp7FindFirstFrame(pr, "permission_result")
	if prf == nil || prf["permission"].(map[string]any)["allow"] != true {
		t.Fatalf("permission_result mismatch: %v", pr)
	}

	qOut := TranslateCanonicalToWebapp(map[string]any{"type": "question_request", "id": "q1", "questions": []any{map[string]any{"q": "选"}}})
	qf := wp7FindFirstFrame(qOut, "question_request")
	if qf == nil || qf["question"].(map[string]any)["id"] != "q1" {
		t.Fatalf("question_request mismatch: %v", qOut)
	}
	qr := TranslateCanonicalToWebapp(map[string]any{"type": "question_resolved", "id": "q1", "cancelled": true, "message": "user cancelled"})
	qrf := wp7FindFirstFrame(qr, "question_result")
	if qrf == nil || qrf["question"].(map[string]any)["cancelled"] != true {
		t.Fatalf("question_resolved cancelled mismatch: %v", qr)
	}

	// interrupted → turn_interrupted，inflight 非 nil。
	inOut := TranslateCanonicalToWebapp(map[string]any{"type": "interrupted", "reason": "server_restart", "lastUserText": "继续"})
	inf := wp7FindFirstFrame(inOut, "turn_interrupted")
	if inf == nil || inf["reason"] != "server_restart" || inf["last_user_text"] != "继续" || inf["inflight"] == nil {
		t.Fatalf("turn_interrupted mismatch: %v", inOut)
	}
	inNil := TranslateCanonicalToWebapp(map[string]any{"type": "interrupted"})
	infNil := wp7FindFirstFrame(inNil, "turn_interrupted")
	if infNil["inflight"] == nil {
		t.Fatalf("turn_interrupted inflight must be non-nil: %v", infNil)
	}

	// rc_gap 浅拷贝透传。
	gapOut := TranslateCanonicalToWebapp(map[string]any{"type": "rc_gap", "missing": float64(7), "stale": true})
	if len(gapOut) != 1 || gapOut[0]["type"] != "rc_gap" || gapOut[0]["stale"] != true {
		t.Fatalf("rc_gap passthrough mismatch: %v", gapOut)
	}
	// reset → rc_gap{stale:true}。
	rstOut := TranslateCanonicalToWebapp(map[string]any{"type": "reset", "missing": 5, "latestSeq": 20})
	if len(rstOut) != 1 || rstOut[0]["type"] != "rc_gap" || rstOut[0]["stale"] != true || rstOut[0]["missing"] != 5 {
		t.Fatalf("reset mapping mismatch: %v", rstOut)
	}

	// error → rc_error 且截断到 <=1000。
	errOut := TranslateCanonicalToWebapp(map[string]any{"type": "error", "message": strings.Repeat("长", 2000)})
	ef := wp7FindFirstFrame(errOut, "rc_error")
	if ef == nil || len([]rune(ef["message"].(string))) > 1000 {
		t.Fatalf("error rc_error mapping/truncation mismatch: %v", ef)
	}
}

func TestWP7CodecWebappStatelessRepeatabilityAndEnvelopeInput(t *testing.T) {
	msg := map[string]any{"type": "text_delta", "text": "abc"}
	a := TranslateCanonicalToWebapp(msg)
	b := TranslateCanonicalToWebapp(msg)
	if !reflect.DeepEqual(a, b) {
		t.Fatalf("TranslateCanonicalToWebapp must be stateless/repeatable: %v vs %v", a, b)
	}
	// 纯函数 turn_done 无上下文也保证 result 非空。
	td := TranslateCanonicalToWebapp(map[string]any{"type": "turn_done"})
	res := wp7FindFirstFrame(td, "result")
	if res == nil || strings.TrimSpace(res["result"].(string)) == "" || res["num_turns"].(int) < 1 {
		t.Fatalf("stateless turn_done invalid: %v", td)
	}
	// 兼容直接传 {seq, msg} envelope。
	envOut := TranslateCanonicalToWebapp(map[string]any{"seq": 3, "msg": msg})
	if len(envOut) == 0 || wp7FindStreamDelta(envOut, "text_delta") == nil {
		t.Fatalf("envelope {seq,msg} input not handled: %v", envOut)
	}
}
