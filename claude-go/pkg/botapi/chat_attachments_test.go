package botapi

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anthropic/claude-go/pkg/botcontract"
)

type attachmentRuntime struct {
	*fakeRuntime
	gotAttachments []botcontract.ChatAttachment
	gotText        string
}

func (r *attachmentRuntime) RunSuperBotTurnWithAttachments(ctx context.Context, userID, userText string, contextKeys []string, attachments []botcontract.ChatAttachment) (string, []botcontract.BotItem, []botcontract.ChatReceipt, error) {
	r.mu.Lock()
	r.gotAttachments = append([]botcontract.ChatAttachment(nil), attachments...)
	r.gotText = userText
	r.turnCalls++
	r.mu.Unlock()
	return "我看到了图片内容", nil, nil, nil
}

func TestChatWithAttachmentsPassedToRuntimeAndPersisted(t *testing.T) {
	dir := t.TempDir()
	imgPath := filepath.Join(dir, "a.png")
	if err := os.WriteFile(imgPath, []byte{0x89, 'P', 'N', 'G'}, 0o600); err != nil {
		t.Fatal(err)
	}
	rt := &attachmentRuntime{fakeRuntime: &fakeRuntime{}}
	env := newTestEnv(t, func(d *Deps) { d.Runtime = rt })

	rec := doSigned(t, env.srv, http.MethodPost, "/api/bot/chat", "u_att", botcontract.ChatRequest{
		Text: "帮我看看这张截图",
		Attachments: []botcontract.ChatAttachment{
			{ID: "att1", Name: "a.png", Kind: "image", MediaType: "image/png", Size: 4, Path: imgPath},
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp botcontract.ChatResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !resp.OK || resp.Reply == nil || !strings.Contains(resp.Reply.Text, "图片内容") {
		t.Fatalf("resp=%+v", resp)
	}
	if len(rt.gotAttachments) != 1 || rt.gotAttachments[0].Name != "a.png" || rt.gotAttachments[0].Path != imgPath {
		t.Fatalf("runtime attachments=%+v", rt.gotAttachments)
	}
	// 用户消息持久化时保留附件元数据
	if resp.UserMessage == nil || len(resp.UserMessage.Attachments) != 1 || resp.UserMessage.Attachments[0].Name != "a.png" {
		t.Fatalf("userMessage=%+v", resp.UserMessage)
	}
	msgs, err := env.st.ListChat(context.Background(), "u_att", 50, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, m := range msgs {
		if m.Role == "user" && len(m.Attachments) == 1 && m.Attachments[0].Path == imgPath {
			found = true
		}
	}
	if !found {
		t.Fatalf("persisted user message missing attachments: %+v", msgs)
	}
}

func TestChatAttachmentsOnlyUsesDefaultTextAndSkipsFastPath(t *testing.T) {
	dir := t.TempDir()
	imgPath := filepath.Join(dir, "a.png")
	if err := os.WriteFile(imgPath, []byte{0x89, 'P', 'N', 'G'}, 0o600); err != nil {
		t.Fatal(err)
	}
	rt := &attachmentRuntime{fakeRuntime: &fakeRuntime{}}
	env := newTestEnv(t, func(d *Deps) { d.Runtime = rt })

	// 文本恰为快捷指令「批准」但带附件时必须走 LLM 轮，附件不能被 0-token 快捷指令吞掉
	rec := doSigned(t, env.srv, http.MethodPost, "/api/bot/chat", "u_att2", botcontract.ChatRequest{
		Text:        "批准",
		ContextKeys: []string{"sub_1"},
		Attachments: []botcontract.ChatAttachment{{Name: "a.png", Kind: "image", Path: imgPath}},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp botcontract.ChatResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.FastPath != "" || !strings.Contains(resp.Reply.Text, "图片内容") {
		t.Fatalf("attachments must bypass fast-path: %+v", resp)
	}
	if len(rt.gotAttachments) != 1 {
		t.Fatalf("runtime got attachments=%+v", rt.gotAttachments)
	}

	// 只带附件无正文：自动补默认指令并调用运行时
	rt.gotAttachments = nil
	rec = doSigned(t, env.srv, http.MethodPost, "/api/bot/chat", "u_att3", botcontract.ChatRequest{
		Attachments: []botcontract.ChatAttachment{{Name: "a.png", Kind: "image", Path: imgPath}},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(rt.gotAttachments) != 1 || strings.TrimSpace(rt.gotText) == "" {
		t.Fatalf("attachments-only failed: atts=%+v text=%q", rt.gotAttachments, rt.gotText)
	}
}

func TestChatAttachmentsUnsupportedRuntimeExplicitError(t *testing.T) {
	dir := t.TempDir()
	imgPath := filepath.Join(dir, "a.png")
	if err := os.WriteFile(imgPath, []byte{0x89, 'P', 'N', 'G'}, 0o600); err != nil {
		t.Fatal(err)
	}
	env := newTestEnv(t, nil) // fakeRuntime 未实现附件接口
	rec := doSigned(t, env.srv, http.MethodPost, "/api/bot/chat", "u_att4", botcontract.ChatRequest{
		Text:        "看图",
		Attachments: []botcontract.ChatAttachment{{Name: "a.png", Kind: "image", Path: imgPath}},
	})
	if rec.Code == http.StatusOK {
		t.Fatalf("unsupported runtime must not succeed: %s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "不支持 Super Bot 附件") {
		t.Fatalf("expected explicit unsupported error, got %s", rec.Body.String())
	}
}
