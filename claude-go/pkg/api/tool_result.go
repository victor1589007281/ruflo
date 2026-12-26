// package api — tool_result 多模态内容拆分工具。
//
// Anthropic 规范允许 tool_result.content 为数组, 其中可含 image 块 (例如
// Claude Code 的 Read 工具返回截图/图片)。types.ContentBlock 的 Content 字段
// 为了向后兼容把数组扁平化成字符串, 旧逻辑会把 image 块按 JSON 文本序列化,
// 导致 base64 图片被当作纯文本送去上游 (单条消息即可膨胀到数十万 token)。
//
// 这里提供翻译层共用的拆分函数: 有图片时返回纯文本 + 图片 data URL;
// 无图片时原样返回旧 Content, 保证既有请求形状逐字节不变。
package api

import (
	"encoding/json"
	"strings"

	"github.com/anthropic/claude-go/pkg/types"
)

// toolResultBlockImageURL 返回 image 内容块的可用 URL (或 base64 data URL)。
func toolResultBlockImageURL(b types.ContentBlock) string {
	if b.Source == nil {
		return ""
	}
	if b.Source.URL != "" {
		return b.Source.URL
	}
	if b.Source.Type == "base64" && b.Source.Data != "" {
		mt := b.Source.MediaType
		if mt == "" {
			mt = "image/png"
		}
		return "data:" + mt + ";base64," + b.Source.Data
	}
	return ""
}

// splitToolResultForTranslation 把 tool_result 拆成纯文本与图片 URL 列表。
// 无结构化 parts 或无图片时返回 (b.Content, nil), 完全沿用旧的扁平化文本行为;
// 有图片时文本只保留 text/其它非图片块, 图片绝不会再以 base64 JSON 形式混进文本。
func splitToolResultForTranslation(b types.ContentBlock) (string, []string) {
	parts := b.ToolResultContentParts()
	if len(parts) == 0 {
		return b.Content, nil
	}
	hasImage := false
	for _, p := range parts {
		if p.Type == types.ContentBlockImage && toolResultBlockImageURL(p) != "" {
			hasImage = true
			break
		}
	}
	if !hasImage {
		return b.Content, nil
	}
	var texts []string
	var images []string
	for _, p := range parts {
		switch p.Type {
		case types.ContentBlockText:
			if p.Text != "" {
				texts = append(texts, p.Text)
			}
		case types.ContentBlockImage:
			if u := toolResultBlockImageURL(p); u != "" {
				images = append(images, u)
				continue
			}
			if raw, err := json.Marshal(p); err == nil {
				texts = append(texts, string(raw))
			}
		default:
			if raw, err := json.Marshal(p); err == nil {
				texts = append(texts, string(raw))
			}
		}
	}
	return strings.Join(texts, "\n"), images
}

// openAIImagePart 构造 chat/completions 的 image_url 内容块。
func openAIImagePart(url string) openAIContentPart {
	return openAIContentPart{Type: "image_url", ImageURL: &struct {
		URL string `json:"url"`
	}{URL: url}}
}
