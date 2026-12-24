// Package ledger 提供沙箱租约账本 (SQLite 实现 sandbox.Ledger) 与孤儿/过期资源回收器 Reaper。
package ledger

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/anthropic/claude-go/pkg/sandbox"
	_ "modernc.org/sqlite"
)

// 账本状态常量。状态机约定为 active -> release_ack -> recyclable -> retired，
// failed / retired 为终态；Store 对其它非空自定义状态字符串也兼容存取（不强制拒绝）。
const (
	StateActive     = "active"
	StateReleaseAck = "release_ack"
	StateRecyclable = "recyclable"
	StateRetired    = "retired"
	StateFailed     = "failed"
)

// SchemaVersion 当前 SQLite 表结构版本（写入 PRAGMA user_version）。
const SchemaVersion = 1

// timeLayout 固定 9 位纳秒的 UTC 时间格式：既完整保留纳秒精度（RFC3339Nano 兼容解析），
// 又保证字符串字典序与时间先后顺序严格一致（避免 "00Z" > "00.1Z" 的字典序陷阱），
// 使 ORDER BY created_at 与按字符串比较过期时间天然正确。
const timeLayout = "2006-01-02T15:04:05.000000000Z"

var _ sandbox.Ledger = (*Store)(nil)

// Store 是 sandbox.Ledger 的 SQLite 实现。
//
// 并发与原子性说明：
//   - 底层 database/sql 设置 SetMaxOpenConns(1)（纯 Go modernc.org/sqlite 单连接最稳，与项目 statestore 一致）；
//   - 写操作额外用进程内互斥锁 mu 串行化，避免多 goroutine 争用触发 SQLITE_BUSY；
//   - epoch fencing 与状态条件更新全部在单条 SQL 语句的 WHERE 子句中原子完成（绝不先 SELECT 再 UPDATE
//     留竞态窗口，也不在 Store 内做隐式重试循环）。
//
// Store 本身不存任何原始敏感 token/凭据，仅持久化 LedgerRecord（其中 OwnerHash 为哈希值）。
type Store struct {
	db        *sql.DB
	mu        sync.Mutex
	closeOnce sync.Once
	closeErr  error
	now       func() time.Time // 供测试或内部时间戳使用
}

// NewSQLite 打开（不存在则创建）指定路径的 SQLite 租约账本。
// 自动以 0700 权限创建父目录，启用 WAL 与 busy_timeout(5000)。
// path 已带查询参数（含 '?'）时改用 '&' 拼接 pragma；特殊 DSN（如 :memory: 或 file:...）不创建目录。
func NewSQLite(path string) (*Store, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("ledger: sqlite path is empty")
	}
	if path != ":memory:" && !strings.HasPrefix(path, "file:") {
		dir := filepath.Dir(path)
		if dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return nil, fmt.Errorf("ledger: create dir %s: %w", dir, err)
			}
		}
	}
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	dsn := path + sep + "_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("ledger: open sqlite: %w", err)
	}
	db.SetMaxOpenConns(1)

	s := &Store{db: db, now: time.Now}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ledger: ping sqlite: %w", err)
	}
	if err := s.initSchema(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) initSchema(ctx context.Context) error {
	var ver int
	if err := s.db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&ver); err != nil {
		return fmt.Errorf("ledger: read user_version: %w", err)
	}
	if ver > SchemaVersion {
		return fmt.Errorf("ledger: unsupported schema version %d (max supported %d)", ver, SchemaVersion)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS leases (
			lease_id TEXT PRIMARY KEY,
			sandbox_id TEXT NOT NULL DEFAULT '',
			driver TEXT NOT NULL DEFAULT '',
			epoch INTEGER NOT NULL DEFAULT 0,
			trust_domain TEXT NOT NULL DEFAULT '',
			owner_hash TEXT NOT NULL DEFAULT '',
			state TEXT NOT NULL DEFAULT '',
			namespace TEXT NOT NULL DEFAULT '',
			pod_name TEXT NOT NULL DEFAULT '',
			container_name TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL DEFAULT '',
			expires_at TEXT NOT NULL DEFAULT '',
			release_ack_at TEXT NOT NULL DEFAULT '',
			recyclable_at TEXT NOT NULL DEFAULT '',
			detail TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE INDEX IF NOT EXISTS idx_leases_state ON leases(state)`,
		`CREATE INDEX IF NOT EXISTS idx_leases_sandbox_id ON leases(sandbox_id)`,
		`CREATE INDEX IF NOT EXISTS idx_leases_expires_at ON leases(expires_at)`,
		fmt.Sprintf(`PRAGMA user_version = %d`, SchemaVersion),
	}
	for _, q := range stmts {
		if _, err := s.db.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("ledger: init schema: %w", err)
		}
	}
	return nil
}

// Close 关闭底层数据库连接；幂等，多次调用返回相同结果且不会 panic。
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		s.closeErr = s.db.Close()
	})
	return s.closeErr
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(timeLayout)
}

func parseTime(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse time %q: %w", s, err)
	}
	return t, nil
}

const selectColumns = `lease_id, sandbox_id, driver, epoch, trust_domain, owner_hash, state,
	namespace, pod_name, container_name, created_at, expires_at, release_ack_at, recyclable_at, detail`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanRecord(sc rowScanner) (LedgerRecord, error) {
	var r LedgerRecord
	var epoch int64
	var createdAt, expiresAt, releaseAckAt, recyclableAt string
	err := sc.Scan(
		&r.LeaseID, &r.SandboxID, &r.Driver, &epoch, &r.TrustDomain, &r.OwnerHash, &r.State,
		&r.Namespace, &r.PodName, &r.ContainerName, &createdAt, &expiresAt,
		&releaseAckAt, &recyclableAt, &r.Detail,
	)
	if err != nil {
		return LedgerRecord{}, err
	}
	r.Epoch = uint64(epoch)
	if r.CreatedAt, err = parseTime(createdAt); err != nil {
		return LedgerRecord{}, err
	}
	if r.ExpiresAt, err = parseTime(expiresAt); err != nil {
		return LedgerRecord{}, err
	}
	if r.ReleaseAckAt, err = parseTime(releaseAckAt); err != nil {
		return LedgerRecord{}, err
	}
	if r.RecyclableAt, err = parseTime(recyclableAt); err != nil {
		return LedgerRecord{}, err
	}
	return r, nil
}

// Put 插入或更新一条租约账本记录（按 lease_id upsert）。
//
// epoch 防栅栏（fencing）语义：
//   - 不存在同 lease_id 记录：直接插入；
//   - 已存在且 existing.epoch <= rec.epoch（同 epoch 或更大 epoch）：允许覆盖更新全部字段；
//   - 已存在且 existing.epoch > rec.epoch：拒绝覆盖，原值保持不变，返回包装 sandbox.ErrLeaseFenced 的错误
//     （errors.Is(err, sandbox.ErrLeaseFenced) == true）。
func (s *Store) Put(ctx context.Context, rec sandbox.LedgerRecord) error {
	if rec.LeaseID == "" {
		return errors.New("ledger: lease_id must not be empty")
	}
	if rec.Epoch > math.MaxInt64 {
		return fmt.Errorf("ledger: epoch %d overflows int64", rec.Epoch)
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	res, err := s.db.ExecContext(ctx, `
		INSERT INTO leases (
			lease_id, sandbox_id, driver, epoch, trust_domain, owner_hash, state,
			namespace, pod_name, container_name, created_at, expires_at,
			release_ack_at, recyclable_at, detail
		) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(lease_id) DO UPDATE SET
			sandbox_id = excluded.sandbox_id,
			driver = excluded.driver,
			epoch = excluded.epoch,
			trust_domain = excluded.trust_domain,
			owner_hash = excluded.owner_hash,
			state = excluded.state,
			namespace = excluded.namespace,
			pod_name = excluded.pod_name,
			container_name = excluded.container_name,
			created_at = excluded.created_at,
			expires_at = excluded.expires_at,
			release_ack_at = excluded.release_ack_at,
			recyclable_at = excluded.recyclable_at,
			detail = excluded.detail
		WHERE leases.epoch <= excluded.epoch`,
		rec.LeaseID, rec.SandboxID, rec.Driver, int64(rec.Epoch), rec.TrustDomain, rec.OwnerHash, rec.State,
		rec.Namespace, rec.PodName, rec.ContainerName, formatTime(rec.CreatedAt), formatTime(rec.ExpiresAt),
		formatTime(rec.ReleaseAckAt), formatTime(rec.RecyclableAt), rec.Detail,
	)
	if err != nil {
		return fmt.Errorf("ledger: put %s: %w", rec.LeaseID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("ledger: put rows affected: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("ledger: put lease %s with stale epoch %d: %w", rec.LeaseID, rec.Epoch, sandbox.ErrLeaseFenced)
	}
	return nil
}

// Get 按 leaseID 查询租约记录。
// 记录不存在时返回 (nil, nil)，方便调用方与 Reaper 直接判空而无需解析 ErrNoRows；
// 存在时返回独立的记录指针副本。
func (s *Store) Get(ctx context.Context, leaseID string) (*sandbox.LedgerRecord, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+selectColumns+` FROM leases WHERE lease_id = ?`, leaseID)
	rec, err := scanRecord(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("ledger: get %s: %w", leaseID, err)
	}
	return &rec, nil
}

// GetBySandboxID 按 sandbox_id 查询最近创建（同创建时间取 epoch 更大者）的一条记录；不存在返回 (nil, nil)。
func (s *Store) GetBySandboxID(ctx context.Context, sandboxID string) (*sandbox.LedgerRecord, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+selectColumns+` FROM leases WHERE sandbox_id = ? ORDER BY created_at DESC, epoch DESC LIMIT 1`, sandboxID)
	rec, err := scanRecord(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("ledger: get by sandbox_id %s: %w", sandboxID, err)
	}
	return &rec, nil
}

// UpdateState 更新租约状态与 detail。
//
// epoch 语义：严格相等（expectedEpoch == 当前记录 epoch）才允许更新；
// expectedEpoch == 0 也是字面严格匹配 epoch == 0，绝不当作通配符。
//   - 记录不存在：返回包装 sandbox.ErrInstanceNotFound 的错误（不创建新记录）；
//   - 记录存在但 epoch 不匹配：返回包装 sandbox.ErrLeaseFenced 的错误，状态保持不变；
//   - 状态变为 release_ack 时写入 release_ack_at（若已有非零值则保留首次确认时间）；
//   - 状态变为 recyclable 时写入 recyclable_at（若已有非零值保留），且若 release_ack_at 为空顺手补上。
func (s *Store) UpdateState(ctx context.Context, leaseID string, expectedEpoch uint64, state string, detail string) error {
	if leaseID == "" {
		return errors.New("ledger: lease_id must not be empty")
	}
	if state == "" {
		return errors.New("ledger: state must not be empty")
	}
	if expectedEpoch > math.MaxInt64 {
		return fmt.Errorf("ledger: update lease %s: %w", leaseID, sandbox.ErrLeaseFenced)
	}
	nowStr := formatTime(s.now())

	s.mu.Lock()
	defer s.mu.Unlock()

	res, err := s.db.ExecContext(ctx, `
		UPDATE leases SET
			state = ?,
			detail = ?,
			release_ack_at = CASE
				WHEN ? IN ('release_ack', 'recyclable') AND release_ack_at = '' THEN ?
				ELSE release_ack_at END,
			recyclable_at = CASE
				WHEN ? = 'recyclable' AND recyclable_at = '' THEN ?
				ELSE recyclable_at END
		WHERE lease_id = ? AND epoch = ?`,
		state, detail, state, nowStr, state, nowStr, leaseID, int64(expectedEpoch),
	)
	if err != nil {
		return fmt.Errorf("ledger: update state %s: %w", leaseID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("ledger: update state rows affected: %w", err)
	}
	if n > 0 {
		return nil
	}

	// UPDATE 未命中：在同一串行写锁内区分"记录不存在"与"epoch 不匹配"。
	var curEpoch int64
	err = s.db.QueryRowContext(ctx, `SELECT epoch FROM leases WHERE lease_id = ?`, leaseID).Scan(&curEpoch)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("ledger: update state lease %s not found: %w", leaseID, sandbox.ErrInstanceNotFound)
	}
	if err != nil {
		return fmt.Errorf("ledger: check epoch %s: %w", leaseID, err)
	}
	return fmt.Errorf("ledger: update lease %s expected epoch %d but current epoch is %d: %w",
		leaseID, expectedEpoch, uint64(curEpoch), sandbox.ErrLeaseFenced)
}

// ListActive 只返回 state = 'active' 的记录（严格口径：不含 release_ack/recyclable/retired/failed），
// 按 created_at 升序（created_at 相同时按 lease_id 升序保证确定性）。无记录时返回空切片。
func (s *Store) ListActive(ctx context.Context) ([]sandbox.LedgerRecord, error) {
	return s.queryRecords(ctx, `SELECT `+selectColumns+` FROM leases WHERE state = ? ORDER BY created_at ASC, lease_id ASC`, StateActive)
}

// ListByStates 返回状态属于 states 集合的全部记录，按 created_at 升序（再按 lease_id 升序）。
// states 为空切片时返回空切片（不报错）。
func (s *Store) ListByStates(ctx context.Context, states []string) ([]sandbox.LedgerRecord, error) {
	if len(states) == 0 {
		return []sandbox.LedgerRecord{}, nil
	}
	placeholders := make([]string, len(states))
	args := make([]any, len(states))
	for i, st := range states {
		placeholders[i] = "?"
		args[i] = st
	}
	q := `SELECT ` + selectColumns + ` FROM leases WHERE state IN (` + strings.Join(placeholders, ",") + `) ORDER BY created_at ASC, lease_id ASC`
	return s.queryRecords(ctx, q, args...)
}

// listAll 返回账本内全部记录（供同包 Reaper 一次性构建快照索引）。
func (s *Store) listAll(ctx context.Context) ([]sandbox.LedgerRecord, error) {
	return s.queryRecords(ctx, `SELECT `+selectColumns+` FROM leases ORDER BY created_at ASC, lease_id ASC`)
}

func (s *Store) queryRecords(ctx context.Context, query string, args ...any) ([]sandbox.LedgerRecord, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("ledger: query: %w", err)
	}
	defer rows.Close()
	out := make([]sandbox.LedgerRecord, 0)
	for rows.Next() {
		rec, err := scanRecord(rows)
		if err != nil {
			return nil, fmt.Errorf("ledger: scan: %w", err)
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("ledger: rows: %w", err)
	}
	return out, nil
}
