// Package gatewaytelemetry 为模型网关的“特性使用与质量”观测提供并发安全的
// 追加式 JSONL 存储。
//
// 两个网关（宿主机 18989 与 K8s 18085）会同时写同一份 stateDir。这里的并发
// 策略不是多进程抢同一个文件再加锁，而是每个网关进程独占一个 shard 文件：
//
//	<stateDir>/gateway/features/<feature>/shards/<gateway>-<instance>.jsonl
//
// 同一进程内用互斥锁串行化写入；跨进程永不碰同一个文件，因此不存在 O_APPEND
// 交错、flock 队列阻塞或进程崩溃留下锁的问题。读者（webapp 后端）扫描 shards
// 目录并按事件 id 合并即可。每个进程的 instance 默认由 main 生成包含 pid +
// 随机后缀的唯一值，滚动更新期间新旧 Pod/进程同时存活也不会共用文件。
package gatewaytelemetry

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// SchemaVersion 是事件外层结构的版本。新增字段保持向后兼容，破坏性变更才递增。
const SchemaVersion = 1

// Event 是每条网关特性事件的公共信封。调用方通过结构体嵌入 Event 追加业务字段：
//
//	type wsEvent struct { gatewaytelemetry.Event; RequestID string `json:"request_id"` }
//
// 嵌入字段在 encoding/json 中会平铺到顶层，后端读取与聚合不需要处理嵌套 data。
type Event struct {
	Schema   int    `json:"schema"`
	ID       string `json:"id"`
	TS       string `json:"ts"`
	Feature  string `json:"feature"`
	Gateway  string `json:"gateway"`
	Instance string `json:"instance"`
	Hostname string `json:"hostname,omitempty"`
	PID      int    `json:"pid"`
}

// Store 是单个特性目录下的进程私有 writer。
type Store struct {
	mu       sync.Mutex
	feature  string
	gateway  string
	instance string
	hostname string
	dir      string
	path     string
	file     *os.File
	seq      atomic.Uint64
}

// NewStore 创建并打开一个独占 shard 文件。gatewayID 表示部署面（host / k8s 等），
// instanceID 必须在并发写入的进程之间唯一；空值时自动生成。
func NewStore(stateDir, feature, gatewayID, instanceID string) (*Store, error) {
	stateDir = strings.TrimSpace(stateDir)
	if stateDir == "" {
		return nil, fmt.Errorf("stateDir 为空")
	}
	feature = sanitizeSegment(feature, "feature")
	gateway := sanitizeSegment(gatewayID, defaultGatewayID())
	hostname, _ := os.Hostname()
	instance := strings.TrimSpace(instanceID)
	if instance != "" {
		instance = sanitizeSegment(instance, "")
	}
	if instance == "" {
		instance = fmt.Sprintf("%s-%d-%s", sanitizeSegment(hostname, "host"), os.Getpid(), randomHex(4))
	}

	dir := filepath.Join(stateDir, "gateway", "features", feature, "shards")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("创建网关遥测目录失败: %w", err)
	}
	path := filepath.Join(dir, gateway+"-"+instance+".jsonl")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, fmt.Errorf("打开网关遥测分片失败: %w", err)
	}
	return &Store{
		feature:  feature,
		gateway:  gateway,
		instance: instance,
		hostname: hostname,
		dir:      dir,
		path:     path,
		file:     f,
	}, nil
}

// DefaultGatewayID 按运行环境给出稳定的部署面标签；main 可用
// CLAUDE_GO_GATEWAY_ID 显式覆盖（例如 host / k8s / k8s-canary）。
func defaultGatewayID() string {
	if strings.TrimSpace(os.Getenv("KUBERNETES_SERVICE_HOST")) != "" {
		return "k8s"
	}
	return "host"
}

// Gateway 返回清洗后的部署面标签。
func (s *Store) Gateway() string {
	if s == nil {
		return ""
	}
	return s.gateway
}

// Instance 返回本进程的实例标识。
func (s *Store) Instance() string {
	if s == nil {
		return ""
	}
	return s.instance
}

// Dir 返回 shard 目录（供启动日志展示）。
func (s *Store) Dir() string {
	if s == nil {
		return ""
	}
	return s.dir
}

// NewEvent 生成本进程内唯一的事件信封。
func (s *Store) NewEvent(now time.Time) Event {
	if now.IsZero() {
		now = time.Now()
	}
	seq := s.seq.Add(1)
	return Event{
		Schema:   SchemaVersion,
		ID:       fmt.Sprintf("%s:%s:%d", s.gateway, s.instance, seq),
		TS:       now.UTC().Format(time.RFC3339Nano),
		Feature:  s.feature,
		Gateway:  s.gateway,
		Instance: s.instance,
		Hostname: s.hostname,
		PID:      os.Getpid(),
	}
}

// Append 追加一条事件。一次 Write 写完整个行，配合 O_APPEND 避免半行交错；
// 同进程并发调用由 mu 串行化。写失败后仍可继续尝试（文件仍打开）。
func (s *Store) Append(event any) error {
	if s == nil {
		return nil
	}
	line, err := marshalJSONLine(event)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.file == nil {
		return fmt.Errorf("网关遥测 writer 已关闭")
	}
	n, err := s.file.Write(line)
	if err != nil {
		return err
	}
	if n != len(line) {
		return fmt.Errorf("网关遥测写入不完整: %d/%d", n, len(line))
	}
	return nil
}

// Close 关闭底层文件。重复调用安全。
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.file == nil {
		return nil
	}
	err := s.file.Close()
	s.file = nil
	return err
}

// Path 返回本进程 shard 文件路径（日志/测试用）。
func (s *Store) Path() string {
	if s == nil {
		return ""
	}
	return s.path
}

func marshalJSONLine(v any) ([]byte, error) {
	b, err := jsonMarshal(v)
	if err != nil {
		return nil, fmt.Errorf("序列化网关遥测事件失败: %w", err)
	}
	if len(b) == 0 || b[len(b)-1] != '\n' {
		b = append(b, '\n')
	}
	return b, nil
}

func sanitizeSegment(raw, fallback string) string {
	v := strings.TrimSpace(raw)
	if v == "" {
		v = fallback
	}
	var b strings.Builder
	for _, r := range v {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	v = strings.Trim(b.String(), "._-")
	if v == "" {
		v = "unknown"
	}
	if len(v) > 80 {
		v = v[:80]
	}
	return v
}

func randomHex(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}
