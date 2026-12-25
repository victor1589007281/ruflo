package botcontract

import (
	"github.com/anthropic/claude-go/pkg/budget"
)

// ValidateBudgetInput 对 API 入口传入的 budget 做严格校验后返回归一化副本：
//   - SchemaVersion 0 视为 1、Source 空时填 defaultSource、空 Mode 视为 inherit；
//   - inherit/unlimited 携带 value、bounded 缺 value 或越界、未知 mode 一律报错（映射 HTTP 400），
//     绝不静默剥掉非法 value；
//   - 不修改调用方传入的指针内容。
func ValidateBudgetInput(c *budget.Contract, defaultSource string) (*budget.Contract, error) {
	if c == nil {
		return nil, nil
	}
	cp := *c
	if cp.SchemaVersion == 0 {
		cp.SchemaVersion = 1
	}
	if cp.Source == "" {
		if defaultSource == "" {
			defaultSource = budget.SourceAPIRequest
		}
		cp.Source = defaultSource
	}
	if cp.WallTimeoutSec.Mode == "" {
		cp.WallTimeoutSec.Mode = budget.ModeInherit
	}
	if cp.MaxTurns.Mode == "" {
		cp.MaxTurns.Mode = budget.ModeInherit
	}
	if cp.MaxTokens.Mode == "" {
		cp.MaxTokens.Mode = budget.ModeInherit
	}
	if err := cp.Validate(); err != nil {
		return nil, err
	}
	return budget.NormalizeAndValidate(&cp)
}
