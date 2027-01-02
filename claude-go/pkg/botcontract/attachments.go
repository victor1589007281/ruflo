package botcontract

// ChatAttachment 是 Super Bot 对话消息携带的附件引用（图片/视频/PDF/文件）。
//
// 传输纪律：附件本体不内联进 /api/bot/chat 的 JSON（HMAC 请求体上限 4MiB），
// 由 webapp BFF 先把文件落到宿主与 claude-go 共享的目录，再把引用元数据（name/
// kind/mediaType/size/path）随消息转发。claude-go 在运行前校验路径落在允许的
// 上传根内，按模型输入能力决定如何注入（image/video/document 内容块或文本内联）。
type ChatAttachment struct {
	ID        string `json:"id,omitempty"`
	Name      string `json:"name"`
	Kind      string `json:"kind,omitempty"`      // image | pdf | video | file
	MediaType string `json:"mediaType,omitempty"` // image/png, video/mp4, application/pdf, ...
	Size      int64  `json:"size,omitempty"`
	Path      string `json:"path,omitempty"` // 共享目录中的绝对路径
}
