package botruntime

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/anthropic/claude-go/pkg/agent/modelconfig"
	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/types"
)

// Super Bot 附件处理纪律：
//   - 附件本体不内联进 /api/bot/chat 请求体（HMAC 上限 4MiB），由 webapp BFF 先落到
//     共享目录，再以引用元数据转发；claude-go 必须校验路径落在允许的上传根内。
//   - 模型是否支持图片/PDF/视频由网关 config.json 的 vision/pdf/video 标注裁决
//     （与 webapp modelCapabilities.ts 同一信源）。不支持的类型明确报错，绝不静默丢附件。
//   - 图片：文本可读（vision=true）时注入 image 内容块（base64 data URL）。
//   - 视频：模型 video=native 或 frames 且 vision=true 时注入 video 内容块（网关负责
//     原生透传或抽帧）；否则明确报错。
//   - PDF：仅 pdf=true 时注入 document 内容块；否则明确报错。
//   - 其他文件：文本类直接内联正文；二进制/大文件给共享目录路径引用并声明 Read 工具
//     可用（Super Bot 会话工具面已补 Read）。

// maxInlineImageBytes / maxInlineVideoBytes / maxInlinePDFBytes / maxInlineTextBytes
// 是直接注入模型内容块时的单文件上限；超过上限明确报错，不截断二进制内容。
const (
	maxInlineImageBytes = 8 * 1024 * 1024
	maxInlineVideoBytes = 64 * 1024 * 1024
	maxInlinePDFBytes   = 16 * 1024 * 1024
	maxInlineTextBytes  = 512 * 1024
)

// SuperBotAttachmentError 是附件校验/能力门控失败的结构化错误（带用户可读说明）。
type SuperBotAttachmentError struct {
	Code    string
	Message string
}

func (e *SuperBotAttachmentError) Error() string {
	if e == nil {
		return ""
	}
	if e.Code != "" {
		return e.Code + ": " + e.Message
	}
	return e.Message
}

// effectiveAttachmentCaps 按模型别名解析模型输入能力。
// 与 webapp modelCapabilities.ts 的派生规则一致：vision=false 不支持视觉；
// pdf 仅显式 true（或兼容旧 derive 规则）；video 仅 native/frames 且 vision=true。
type attachmentCaps struct {
	image bool
	pdf   bool
	video bool
}

func normalizeVideoMode(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "native":
		return "native"
	case "frames":
		return "frames"
	default:
		return "none"
	}
}

func (r *Runtime) resolveAttachmentCaps(ctx context.Context, modelAlias string) attachmentCaps {
	if r == nil || r.cfg.ModelResolver == nil {
		return attachmentCaps{}
	}
	rc := r.cfg.ModelResolver.ResolveAlias(strings.TrimSpace(modelAlias))
	image := rc.Vision
	video := image && normalizeVideoMode(rc.Video) != "none"
	// PDF 标注: modelconfig.ResolvedConfig.PDF 显式 true 才算支持；为兼容旧配置里
	// 缺省的 anthropic 文本模型，不在此处做启发式派生（保守关闭）。
	pdf := rc.PDF
	return attachmentCaps{image: image, pdf: pdf, video: video}
}

// resolveAttachmentCapsFromModelConfig 供测试/无 resolver 时从 modelconfig ResolvedConfig 构造。
func attachmentCapsFromResolvedConfig(rc modelconfig.ResolvedConfig) attachmentCaps {
	image := rc.Vision
	return attachmentCaps{
		image: image,
		pdf:   rc.PDF,
		video: image && normalizeVideoMode(rc.Video) != "none",
	}
}

func attachmentKindNormalized(kind, mediaType, name string) string {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "image", "video", "pdf":
		return strings.ToLower(strings.TrimSpace(kind))
	}
	mt := strings.ToLower(strings.TrimSpace(mediaType))
	switch {
	case strings.HasPrefix(mt, "image/"):
		return "image"
	case strings.HasPrefix(mt, "video/"):
		return "video"
	case mt == "application/pdf":
		return "pdf"
	}
	ext := strings.ToLower(filepath.Ext(name))
	switch ext {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp", ".heic", ".heif":
		return "image"
	case ".mp4", ".m4v", ".webm", ".mov", ".avi", ".mkv", ".mpeg", ".mpg", ".3gp", ".flv", ".wmv":
		return "video"
	case ".pdf":
		return "pdf"
	}
	return "file"
}

func attachmentMime(mt, kind, name string) string {
	mt = strings.TrimSpace(mt)
	// 通用二进制类型在扩展名已知是图片/视频/PDF 时不可信（如 .pdf 未在 MIME 表里时
	// 上游会退化成 application/octet-stream），按 kind/扩展名归一到正确 MIME。
	if mt != "" && !(strings.EqualFold(mt, "application/octet-stream") && kind != "file") {
		return mt
	}
	ext := strings.ToLower(filepath.Ext(name))
	switch ext {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".bmp":
		return "image/bmp"
	case ".heic", ".heif":
		return "image/heic"
	case ".mp4", ".m4v":
		return "video/mp4"
	case ".webm":
		return "video/webm"
	case ".mov":
		return "video/quicktime"
	case ".avi":
		return "video/x-msvideo"
	case ".mkv":
		return "video/x-matroska"
	case ".mpeg", ".mpg":
		return "video/mpeg"
	case ".3gp":
		return "video/3gpp"
	case ".pdf":
		return "application/pdf"
	}
	switch kind {
	case "image":
		return "image/png"
	case "video":
		return "video/mp4"
	case "pdf":
		return "application/pdf"
	}
	return "application/octet-stream"
}

func isTextLikeAttachment(name, mimeType string, data []byte) bool {
	mt := strings.ToLower(strings.TrimSpace(mimeType))
	if strings.HasPrefix(mt, "text/") {
		return isLikelyTextBytes(data)
	}
	if mt == "application/json" || mt == "application/xml" || mt == "application/yaml" ||
		mt == "application/x-yaml" || strings.HasSuffix(mt, "+json") || strings.HasSuffix(mt, "+xml") {
		return isLikelyTextBytes(data)
	}
	ext := strings.ToLower(filepath.Ext(name))
	switch ext {
	case ".md", ".markdown", ".txt", ".log", ".csv", ".tsv", ".json", ".jsonl", ".yaml", ".yml",
		".toml", ".ini", ".xml", ".html", ".htm", ".css", ".scss", ".js", ".jsx", ".mjs", ".cjs",
		".ts", ".tsx", ".vue", ".go", ".py", ".rb", ".java", ".kt", ".rs", ".c", ".cc", ".cpp",
		".h", ".hpp", ".cs", ".php", ".sh", ".bash", ".zsh", ".sql", ".graphql", ".proto",
		".conf", ".env", ".gitignore":
		return isLikelyTextBytes(data)
	}
	return false
}

func isLikelyTextBytes(data []byte) bool {
	if len(data) == 0 {
		return true
	}
	head := data
	if len(head) > 8192 {
		head = head[:8192]
	}
	if bytes.IndexByte(head, 0) >= 0 {
		return false
	}
	return utf8.Valid(head)
}

// allowedAttachmentRoots 返回附件可被读取的目录白名单。
// 由 BOT_ATTACHMENT_ROOTS（冒号分隔）或 BOT_ATTACHMENT_DIR / BOT_STATE_DIR 派生；
// 默认 /mnt/data/claude-go/bot/uploads 与 /mnt/data/claude-go（容器环境）。
func allowedAttachmentRoots() []string {
	var roots []string
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			return
		}
		if real, err := filepath.EvalSymlinks(abs); err == nil {
			abs = real
		}
		for _, x := range roots {
			if x == abs {
				return
			}
		}
		roots = append(roots, abs)
	}
	if env := strings.TrimSpace(os.Getenv("BOT_ATTACHMENT_ROOTS")); env != "" {
		for _, p := range strings.Split(env, string(os.PathListSeparator)) {
			add(p)
		}
	}
	add(os.Getenv("BOT_ATTACHMENT_DIR"))
	if d := strings.TrimSpace(os.Getenv("BOT_STATE_DIR")); d != "" {
		add(d)
	}
	add("/mnt/data/claude-go")
	add(filepath.Join(os.TempDir(), "superbot-attachments"))
	return roots
}

// resolveAttachmentFilePath 校验附件路径在允许的根目录内并读取文件元信息。
func resolveAttachmentFilePath(raw string) (abs string, data []byte, info os.FileInfo, err error) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "", nil, nil, &SuperBotAttachmentError{Code: "attachment_path_missing", Message: "附件缺少文件路径"}
	}
	if !filepath.IsAbs(p) {
		return "", nil, nil, &SuperBotAttachmentError{Code: "attachment_path_invalid", Message: "附件路径必须是绝对路径"}
	}
	real, rerr := filepath.EvalSymlinks(p)
	if rerr != nil {
		return "", nil, nil, &SuperBotAttachmentError{Code: "attachment_not_found", Message: "附件文件不存在或无法读取: " + filepath.Base(p)}
	}
	allowed := false
	for _, root := range allowedAttachmentRoots() {
		if withinAttachmentRoot(root, real) {
			allowed = true
			break
		}
	}
	if !allowed {
		return "", nil, nil, &SuperBotAttachmentError{Code: "attachment_path_forbidden", Message: "附件路径不在允许的上传目录内"}
	}
	st, serr := os.Stat(real)
	if serr != nil || !st.Mode().IsRegular() {
		return "", nil, nil, &SuperBotAttachmentError{Code: "attachment_not_found", Message: "附件不是可读的普通文件"}
	}
	rawData, derr := os.ReadFile(real)
	if derr != nil {
		return "", nil, nil, &SuperBotAttachmentError{Code: "attachment_read_failed", Message: "读取附件失败: " + filepath.Base(p)}
	}
	return real, rawData, st, nil
}

func withinAttachmentRoot(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// buildSuperBotAttachmentInput 校验附件能力并生成附加内容块与正文。
// 返回的 blocks 是注入模型的多模态块（image/video/document），文本类文件内联追加到 text，
// 其他二进制文件以「路径引用」方式交给模型（Super Bot 会话工具面已启用 Read）。
func buildSuperBotAttachmentInput(text string, atts []botcontract.ChatAttachment, caps attachmentCaps, maxAttachments int) (string, []types.ContentBlock, error) {
	if len(atts) == 0 {
		return text, nil, nil
	}
	if maxAttachments > 0 && len(atts) > maxAttachments {
		return "", nil, &SuperBotAttachmentError{
			Code:    "too_many_attachments",
			Message: fmt.Sprintf("一次最多携带 %d 个附件", maxAttachments),
		}
	}
	blocks := make([]types.ContentBlock, 0, len(atts))
	var textExtras []string
	refs := make([]string, 0)

	for idx, att := range atts {
		label := strings.TrimSpace(att.Name)
		if label == "" {
			label = filepath.Base(strings.TrimSpace(att.Path))
		}
		if label == "" {
			label = fmt.Sprintf("附件%d", idx+1)
		}
		kind := attachmentKindNormalized(att.Kind, att.MediaType, label)
		abs, data, info, err := resolveAttachmentFilePath(att.Path)
		if err != nil {
			return "", nil, err
		}
		if info.Size() == 0 {
			return "", nil, &SuperBotAttachmentError{Code: "attachment_empty", Message: fmt.Sprintf("附件「%s」是空文件", label)}
		}
		mime := attachmentMime(att.MediaType, kind, label)

		switch kind {
		case "image":
			if !caps.image {
				return "", nil, &SuperBotAttachmentError{
					Code:    "attachment_kind_unsupported",
					Message: "当前模型不支持图片输入，无法读取附件「" + label + "」；请切换支持视觉的模型后再试",
				}
			}
			if info.Size() > maxInlineImageBytes {
				return "", nil, &SuperBotAttachmentError{
					Code:    "attachment_too_large",
					Message: fmt.Sprintf("图片「%s」超过 %dMB 上限", label, maxInlineImageBytes/(1024*1024)),
				}
			}
			blocks = append(blocks, types.ContentBlock{
				Type: types.ContentBlockImage,
				Source: &types.MediaSource{
					Type:      "base64",
					MediaType: mime,
					Data:      base64.StdEncoding.EncodeToString(data),
				},
			})
		case "video":
			if !caps.video {
				return "", nil, &SuperBotAttachmentError{
					Code:    "attachment_kind_unsupported",
					Message: "当前模型不支持视频输入，无法读取附件「" + label + "」；请切换支持视频的模型后再试",
				}
			}
			if info.Size() > maxInlineVideoBytes {
				return "", nil, &SuperBotAttachmentError{
					Code:    "attachment_too_large",
					Message: fmt.Sprintf("视频「%s」超过 %dMB 上限", label, maxInlineVideoBytes/(1024*1024)),
				}
			}
			blocks = append(blocks, types.ContentBlock{
				Type: types.ContentBlockVideo,
				Source: &types.MediaSource{
					Type:      "base64",
					MediaType: mime,
					Data:      base64.StdEncoding.EncodeToString(data),
				},
			})
		case "pdf":
			if !caps.pdf {
				return "", nil, &SuperBotAttachmentError{
					Code:    "attachment_kind_unsupported",
					Message: "当前模型不支持 PDF 直读，无法读取附件「" + label + "」；请切换支持 PDF 的模型（如 anthropic 协议模型）后再试",
				}
			}
			if info.Size() > maxInlinePDFBytes {
				return "", nil, &SuperBotAttachmentError{
					Code:    "attachment_too_large",
					Message: fmt.Sprintf("PDF「%s」超过 %dMB 上限", label, maxInlinePDFBytes/(1024*1024)),
				}
			}
			blocks = append(blocks, types.ContentBlock{
				Type: types.ContentBlockDocument,
				Source: &types.MediaSource{
					Type:      "base64",
					MediaType: mime,
					Data:      base64.StdEncoding.EncodeToString(data),
				},
			})
		default:
			if isTextLikeAttachment(label, mime, data) {
				if len(data) > maxInlineTextBytes {
					refs = append(refs, fmt.Sprintf("- %s (%s, %d 字节)", abs, label, len(data)))
					continue
				}
				textExtras = append(textExtras, fmt.Sprintf("\n\n[附件 %s]\n%s", label, string(data)))
				continue
			}
			refs = append(refs, fmt.Sprintf("- %s (%s, %s, %d 字节)", abs, label, mime, info.Size()))
		}
	}

	out := text
	for _, extra := range textExtras {
		out += extra
	}
	if len(refs) > 0 {
		out += "\n\n[附件文件路径（可用 Read 工具读取）]\n" + strings.Join(refs, "\n")
	}
	return out, blocks, nil
}
