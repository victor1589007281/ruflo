package agentproto

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultMaxFrameBytes = 8 << 20 // 8 MiB 单行帧上限（防恶意超长行撑爆内存）
	maxChunkBytes        = 32 * 1024
	execStreamBufSize    = 256 // 客户端每个 Exec 流对外 channel 缓冲（>=64）
	lruCapacity          = 4096
	handshakeTimeout     = 10 * time.Second
)

// frameWriter 串行化单连接写帧：互斥锁 + 单次完整字节写出，保证多 goroutine 并发写不交叉撕裂。
type frameWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (fw *frameWriter) write(f *Frame, maxBytes int) error {
	b, err := json.Marshal(f)
	if err != nil {
		return err
	}
	if maxBytes > 0 && len(b) > maxBytes {
		return &Error{Code: ErrCodeFrameTooLarge, Message: "outbound frame exceeds max bytes"}
	}
	b = append(b, '\n')
	fw.mu.Lock()
	defer fw.mu.Unlock()
	for len(b) > 0 {
		n, err := fw.w.Write(b)
		if err != nil {
			return err
		}
		if n <= 0 {
			return io.ErrShortWrite
		}
		b = b[n:]
	}
	return nil
}

// readFrame 读取一行 JSON 并反序列化为 Frame，严格限制单行最大字节数。
// 正常 EOF（连接干净关闭且缓冲无残留半行）返回 io.EOF；半行断开返回 io.ErrUnexpectedEOF。
func readFrame(br *bufio.Reader, maxBytes int) (*Frame, error) {
	if maxBytes <= 0 {
		maxBytes = defaultMaxFrameBytes
	}
	var line []byte
	for {
		frag, err := br.ReadSlice('\n')
		if len(line)+len(frag) > maxBytes {
			return nil, &Error{Code: ErrCodeFrameTooLarge, Message: "inbound frame exceeds max bytes"}
		}
		line = append(line, frag...)
		if err == nil {
			break
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if err == io.EOF {
			if len(line) == 0 {
				return nil, io.EOF
			}
			return nil, io.ErrUnexpectedEOF
		}
		return nil, err
	}
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return nil, &Error{Code: ErrCodeBadFrame, Message: "empty frame line"}
	}
	var f Frame
	if err := json.Unmarshal(line, &f); err != nil {
		// 错误消息不回显原始行内容，防止畸形请求里的敏感字段泄进日志。
		return nil, &Error{Code: ErrCodeBadFrame, Message: "invalid JSON frame"}
	}
	return &f, nil
}

var fallbackIDCounter atomic.Uint64

func newID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err == nil {
		return hex.EncodeToString(b[:])
	}
	return fmt.Sprintf("fb-%d-%d", time.Now().UnixNano(), fallbackIDCounter.Add(1))
}

// redactSecret 防止 token 意外出现在错误消息或日志中。
func redactSecret(s, secret string) string {
	if secret == "" || !strings.Contains(s, secret) {
		return s
	}
	return strings.ReplaceAll(s, secret, "***")
}
