package botruntime

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/anthropic/claude-go/pkg/botcontract"
)

// bot_superbot_config 是 Super Bot·头狼 自身模型配置的单行全局表（id=1）。
// 与 bot_role_meta 分离：头狼是全局共享会话，不走按用户/角色的角色配置表。
const superBotConfigDDL = `
CREATE TABLE IF NOT EXISTS bot_superbot_config (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    model_alias TEXT NOT NULL DEFAULT '',
    updated_at TEXT NOT NULL DEFAULT ''
);
`

const maxSuperBotModelAliasLen = 128

func validSuperBotModelAlias(alias string) error {
	if alias == "" {
		return nil
	}
	if len(alias) > maxSuperBotModelAliasLen {
		return fmt.Errorf("%w: modelAlias 长度不能超过 %d", botcontract.ErrInvalidInput, maxSuperBotModelAliasLen)
	}
	for _, r := range alias {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return fmt.Errorf("%w: modelAlias 不能包含空白或控制字符", botcontract.ErrInvalidInput)
		}
	}
	return nil
}

// defaultSuperBotModelAlias 返回未持久化覆盖时的默认模型：cfg.ModelAlias（来自 BOT_DEFAULT_MODEL）> 代码默认值。
func (r *Runtime) defaultSuperBotModelAlias() string {
	if r != nil {
		if m := strings.TrimSpace(r.cfg.ModelAlias); m != "" {
			return m
		}
	}
	return botcontract.DefaultModelAlias
}

func (r *Runtime) loadSuperBotOverride(ctx context.Context) (modelAlias, updatedAt string, err error) {
	if r == nil || r.st == nil {
		return "", "", errors.New("botruntime: Runtime 未初始化")
	}
	db, err := r.sideDBConn(ctx)
	if err != nil {
		return "", "", err
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	err = db.QueryRowContext(cctx, `SELECT model_alias, updated_at FROM bot_superbot_config WHERE id = 1`).Scan(&modelAlias, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	return strings.TrimSpace(modelAlias), updatedAt, nil
}

func (r *Runtime) superBotConfigSnapshot(ctx context.Context) (*botcontract.SuperBotConfig, error) {
	override, updatedAt, err := r.loadSuperBotOverride(ctx)
	if err != nil {
		return nil, err
	}
	def := r.defaultSuperBotModelAlias()
	effective := def
	source := "default"
	if override != "" {
		effective = override
		source = "override"
	}
	return &botcontract.SuperBotConfig{
		ModelAlias:          override,
		EffectiveModelAlias: effective,
		DefaultModelAlias:   def,
		Source:              source,
		UpdatedAt:           updatedAt,
	}, nil
}

// GetSuperBotConfig 读取头狼自身模型配置及当前生效模型（不触发任何会话/回合）。
func (r *Runtime) GetSuperBotConfig(ctx context.Context) (*botcontract.SuperBotConfig, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	return r.superBotConfigSnapshot(ctx)
}

// SetSuperBotConfig 持久化头狼自身模型；modelAlias 为空表示清空覆盖、继承默认模型。
// 只写配置表，不在此处直接 Ensure 会话（避免打断正在执行的回合）；下一次 RunSuperBotTurn 解析并同步 Spec。
func (r *Runtime) SetSuperBotConfig(ctx context.Context, modelAlias string) (*botcontract.SuperBotConfig, error) {
	if r == nil || r.st == nil {
		return nil, errors.New("botruntime: Runtime 未初始化")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	alias := strings.TrimSpace(modelAlias)
	if err := validSuperBotModelAlias(alias); err != nil {
		return nil, err
	}
	db, err := r.sideDBConn(ctx)
	if err != nil {
		return nil, err
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	now := nowStr()
	if _, err := db.ExecContext(cctx, `INSERT INTO bot_superbot_config (id, model_alias, updated_at) VALUES (1, ?, ?)
ON CONFLICT(id) DO UPDATE SET model_alias = excluded.model_alias, updated_at = excluded.updated_at`, alias, now); err != nil {
		return nil, err
	}
	return r.superBotConfigSnapshot(ctx)
}

// effectiveSuperBotModelAlias 解析头狼本轮实际使用的模型：持久化覆盖 > BOT_DEFAULT_MODEL/cfg > 代码默认值。
func (r *Runtime) effectiveSuperBotModelAlias(ctx context.Context) (string, error) {
	cfg, err := r.superBotConfigSnapshot(ctx)
	if err != nil {
		return "", err
	}
	return cfg.EffectiveModelAlias, nil
}
