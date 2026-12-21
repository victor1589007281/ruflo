package api

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sync/atomic"
	"time"
)

var streamMessageIDSeq uint64

// newStreamMessageID 生成一个非空、进程内/跨重启都实用的唯一 assistant message id。
//
// Claude Code 压缩上下文时按 assistant.message.id 把消息分组 (reactive compact 的
// n2 分组按 id 切分)。流式翻译器在收到 response.created 之前就发 message_start 时
// 曾把 id 写成空串，导致整个会话所有助手消息 id 都是 ""，最终只剩一个分组、压缩报
// too_few_groups 并触发失败熔断。上游没给 id 时必须兜底一个唯一 id。
func newStreamMessageID() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err == nil {
		return "msg_" + hex.EncodeToString(b[:])
	}
	return fmt.Sprintf("msg_%x_%x", time.Now().UnixNano(), atomic.AddUint64(&streamMessageIDSeq, 1))
}
