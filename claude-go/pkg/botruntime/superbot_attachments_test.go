package botruntime

import (
	"context"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anthropic/claude-go/pkg/agent/modelconfig"
	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/sessionapi"
	"github.com/anthropic/claude-go/pkg/types"
)

func writeTestFile(t *testing.T, dir, name string, data []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
	return p
}

func testAttachmentCapsResolver() *modelconfig.ConfigResolver {
	reg := modelconfig.NewProviderRegistry()
	reg.RegisterProvider(modelconfig.ProviderConfig{
		Name:    "opencode",
		BaseURL: "http://gw.invalid/v1",
		APIKey:  "k",
		Models: map[string]modelconfig.ModelConfig{
			"opencode:vision-only": {Vision: true, PDF: false, Video: "frames"},
			"opencode:no-vision":   {Vision: false, PDF: false, Video: "none"},
			"opencode:with-pdf":    {Vision: true, PDF: true, Video: "native"},
		},
	})
	return modelconfig.NewConfigResolver(reg, modelconfig.GlobalConfig{DefaultModelAlias: "opencode:vision-only"}, nil)
}

func TestBuildSuperBotAttachmentInputKindsAndGating(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("BOT_ATTACHMENT_ROOTS", dir)
	png := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x00, 0x01}
	imgPath := writeTestFile(t, dir, "a.png", png)
	mp4 := []byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'm', 'p', '4', '2'}
	vidPath := writeTestFile(t, dir, "v.mp4", mp4)
	pdfData := []byte("%PDF-1.4 minimal")
	pdfPath := writeTestFile(t, dir, "doc.pdf", pdfData)
	txtPath := writeTestFile(t, dir, "note.md", []byte("# 标题\nhello 附件"))
	binPath := writeTestFile(t, dir, "data.bin", []byte{0x00, 0x01, 0x02, 0x03})

	capsVision := attachmentCaps{image: true, pdf: false, video: true}
	capsNone := attachmentCaps{image: false, pdf: false, video: false}
	capsPDF := attachmentCaps{image: true, pdf: true, video: true}

	// 图片 → image 块（base64，media type 归一）
	text, blocks, err := buildSuperBotAttachmentInput("看图", []botcontract.ChatAttachment{
		{Name: "a.png", Kind: "image", MediaType: "image/png", Path: imgPath},
	}, capsVision, 8)
	if err != nil {
		t.Fatalf("image block: %v", err)
	}
	if text != "看图" || len(blocks) != 1 || blocks[0].Type != types.ContentBlockImage {
		t.Fatalf("image block mismatch: text=%q blocks=%+v", text, blocks)
	}
	if blocks[0].Source == nil || blocks[0].Source.Type != "base64" || blocks[0].Source.MediaType != "image/png" ||
		blocks[0].Source.Data != base64.StdEncoding.EncodeToString(png) {
		t.Fatalf("image source mismatch: %+v", blocks[0].Source)
	}

	// 视觉不支持 → 明确报错（不静默丢图）
	_, _, err = buildSuperBotAttachmentInput("看图", []botcontract.ChatAttachment{
		{Name: "a.png", Kind: "image", MediaType: "image/png", Path: imgPath},
	}, capsNone, 8)
	var sbe *SuperBotAttachmentError
	if !errors.As(err, &sbe) || sbe.Code != "attachment_kind_unsupported" {
		t.Fatalf("expected attachment_kind_unsupported, got %v", err)
	}

	// 视频 → video 块（frames/native 且 vision=true 允许）
	_, blocks, err = buildSuperBotAttachmentInput("看视频", []botcontract.ChatAttachment{
		{Name: "v.mp4", Kind: "video", MediaType: "video/mp4", Path: vidPath},
	}, capsVision, 8)
	if err != nil || len(blocks) != 1 || blocks[0].Type != types.ContentBlockVideo || blocks[0].Source.Data != base64.StdEncoding.EncodeToString(mp4) {
		t.Fatalf("video block mismatch: err=%v blocks=%+v", err, blocks)
	}
	// 视频不支持 → 明确报错
	_, _, err = buildSuperBotAttachmentInput("看视频", []botcontract.ChatAttachment{
		{Name: "v.mp4", Kind: "video", MediaType: "video/mp4", Path: vidPath},
	}, capsNone, 8)
	if !errors.As(err, &sbe) || sbe.Code != "attachment_kind_unsupported" {
		t.Fatalf("expected video unsupported, got %v", err)
	}

	// PDF：pdf=true 允许；false 明确报错
	_, blocks, err = buildSuperBotAttachmentInput("读 pdf", []botcontract.ChatAttachment{
		{Name: "doc.pdf", Kind: "pdf", MediaType: "application/pdf", Path: pdfPath},
	}, capsPDF, 8)
	if err != nil || len(blocks) != 1 || blocks[0].Type != types.ContentBlockDocument {
		t.Fatalf("pdf block mismatch: err=%v blocks=%+v", err, blocks)
	}
	_, _, err = buildSuperBotAttachmentInput("读 pdf", []botcontract.ChatAttachment{
		{Name: "doc.pdf", Kind: "pdf", MediaType: "application/pdf", Path: pdfPath},
	}, capsVision, 8)
	if !errors.As(err, &sbe) || sbe.Code != "attachment_kind_unsupported" {
		t.Fatalf("expected pdf unsupported, got %v", err)
	}

	// 文本文件 → 内联正文
	out, blocks, err := buildSuperBotAttachmentInput("读一下", []botcontract.ChatAttachment{
		{Name: "note.md", Kind: "file", MediaType: "text/markdown", Path: txtPath},
	}, capsNone, 8)
	if err != nil || len(blocks) != 0 || !strings.Contains(out, "hello 附件") || !strings.Contains(out, "[附件 note.md]") {
		t.Fatalf("text attachment mismatch: err=%v out=%q blocks=%+v", err, out, blocks)
	}

	// 二进制文件 → 路径引用（Read 可用）
	out, blocks, err = buildSuperBotAttachmentInput("看二进制", []botcontract.ChatAttachment{
		{Name: "data.bin", Kind: "file", MediaType: "application/octet-stream", Path: binPath},
	}, capsNone, 8)
	if err != nil || len(blocks) != 0 || !strings.Contains(out, binPath) || !strings.Contains(out, "Read") {
		t.Fatalf("binary ref mismatch: err=%v out=%q", err, out)
	}

	// 越权路径 → forbidden
	outside := writeTestFile(t, t.TempDir(), "evil.png", png)
	_, _, err = buildSuperBotAttachmentInput("x", []botcontract.ChatAttachment{
		{Name: "evil.png", Kind: "image", Path: outside},
	}, capsVision, 8)
	if !errors.As(err, &sbe) || sbe.Code != "attachment_path_forbidden" {
		t.Fatalf("expected attachment_path_forbidden, got %v", err)
	}

	// 空文件 → 明确报错
	empty := writeTestFile(t, dir, "empty.txt", nil)
	_, _, err = buildSuperBotAttachmentInput("x", []botcontract.ChatAttachment{
		{Name: "empty.txt", Kind: "file", Path: empty},
	}, capsNone, 8)
	if !errors.As(err, &sbe) || sbe.Code != "attachment_empty" {
		t.Fatalf("expected attachment_empty, got %v", err)
	}

	// 超过上限 → too_many_attachments
	_, _, err = buildSuperBotAttachmentInput("x", []botcontract.ChatAttachment{
		{Name: "a.png", Kind: "image", Path: imgPath}, {Name: "a.png", Kind: "image", Path: imgPath},
	}, capsVision, 1)
	if !errors.As(err, &sbe) || sbe.Code != "too_many_attachments" {
		t.Fatalf("expected too_many_attachments, got %v", err)
	}
}

// blocksFakeExecutor 记录 RunWithBlocks 收到的 blocks，验证多模态内容块真正到达执行器。
type blocksFakeExecutor struct {
	*fakeExecutor
	lastBlocks []types.ContentBlock
	lastID     string
	lastText   string
}

func (b *blocksFakeExecutor) RunWithBlocks(ctx context.Context, runID, id, text string, blocks []types.ContentBlock, obs sessionapi.RunObserver) (string, error) {
	b.mu.Lock()
	b.lastBlocks = append([]types.ContentBlock(nil), blocks...)
	b.lastID = id
	b.lastText = text
	b.mu.Unlock()
	return "已查看附件", nil
}

func TestRunSuperBotTurnWithAttachmentsInjectsBlocks(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("BOT_ATTACHMENT_ROOTS", dir)
	imgPath := writeTestFile(t, dir, "shot.png", []byte{0x89, 'P', 'N', 'G', 1, 2, 3})

	st := openTestStore(t)
	fx := &blocksFakeExecutor{fakeExecutor: newFakeExecutor()}
	rt, err := New(st, fx, Config{
		Cwd: t.TempDir(), ModelAlias: "opencode:vision-only",
		ModelResolver: testAttachmentCapsResolver(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { rt.Stop() })

	reply, _, _, err := rt.RunSuperBotTurnWithAttachments(context.Background(), "u_att", "看看这张图", nil, []botcontract.ChatAttachment{
		{Name: "shot.png", Kind: "image", MediaType: "image/png", Path: imgPath},
	})
	if err != nil {
		t.Fatalf("RunSuperBotTurnWithAttachments: %v", err)
	}
	if reply != "已查看附件" {
		t.Fatalf("reply=%q", reply)
	}
	if fx.lastID != botcontract.SuperBotSessionID || len(fx.lastBlocks) != 1 || fx.lastBlocks[0].Type != types.ContentBlockImage {
		t.Fatalf("blocks not delivered: id=%q blocks=%+v", fx.lastID, fx.lastBlocks)
	}

	// 无附件时仍走原路径（fakeExecutor.Run 记录调用）
	if _, _, _, err := rt.RunSuperBotTurn(context.Background(), "u_att2", "普通消息", nil); err != nil {
		t.Fatalf("RunSuperBotTurn: %v", err)
	}
}

func TestRunSuperBotTurnWithAttachmentsRejectsUnsupportedModel(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("BOT_ATTACHMENT_ROOTS", dir)
	imgPath := writeTestFile(t, dir, "shot.png", []byte{0x89, 'P', 'N', 'G', 1, 2, 3})
	st := openTestStore(t)
	fx := &blocksFakeExecutor{fakeExecutor: newFakeExecutor()}
	rt, err := New(st, fx, Config{
		Cwd: t.TempDir(), ModelAlias: "opencode:no-vision",
		ModelResolver: testAttachmentCapsResolver(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { rt.Stop() })

	_, _, _, err = rt.RunSuperBotTurnWithAttachments(context.Background(), "u_att", "看看这张图", nil, []botcontract.ChatAttachment{
		{Name: "shot.png", Kind: "image", MediaType: "image/png", Path: imgPath},
	})
	var sbe *SuperBotAttachmentError
	if !errors.As(err, &sbe) || sbe.Code != "attachment_kind_unsupported" {
		t.Fatalf("expected unsupported error, got %v", err)
	}
	// 未创建空 run，执行器未收到调用
	if len(fx.lastBlocks) != 0 {
		t.Fatalf("rejected attachment must not invoke executor: %+v", fx.lastBlocks)
	}
}
