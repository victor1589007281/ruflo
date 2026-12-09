package types

// ToolReceipt 是一次工具执行的**结构化公开事实**，只供守卫与审计读取。
//
// 它与回给模型的 tool_result 文本是两条独立的通道：
//   - 文本可以截断、可以加提示、可以被弱模型后处理改写；
//   - 回执必须是截断前的真实退出码 / stdout / stderr / 文件事实，且不带任何
//     模型自述。
//
// 字段全部 json 可序列化，但挂在 ContentBlock 上时用 json:"-"：它是进程内旁路，
// 不属于 Anthropic Messages API，也绝不能发给 provider。
type ToolReceipt struct {
	Tool     string     `json:"tool"`
	ExitCode *int       `json:"exit_code,omitempty"`
	Stdout   string     `json:"stdout,omitempty"`
	Stderr   string     `json:"stderr,omitempty"`
	IsError  bool       `json:"is_error,omitempty"`
	Files    []FileFact `json:"files,omitempty"`
}

// FileFact 描述一次工具调用之后某个路径的文件事实。
//
// Exists=false 也是一条事实（文件被删了 / 从未存在），必须能被守卫读到；
// 用零值结构而不是“缺失”表达，避免守卫把“没采集”误判成“不存在”。
type FileFact struct {
	Path   string `json:"path"`
	Exists bool   `json:"exists"`
	Size   int64  `json:"size,omitempty"`
	SHA256 string `json:"sha256,omitempty"`
}
