package botcontract

import (
	"errors"
	"fmt"
)

// VersionConflictError 让调用方经 errors.As 拿到当前版本号与冲突详情。
type VersionConflictError struct {
	CurrentVersion int64
	Expected       int64
	Detail         string
}

func (e *VersionConflictError) Error() string {
	return fmt.Sprintf("bot: version conflict (expected %d, current %d): %s", e.Expected, e.CurrentVersion, e.Detail)
}

func (e *VersionConflictError) Unwrap() error { return ErrVersionConflict }

var (
	ErrNotFound           = errors.New("bot: not found")
	ErrVersionConflict    = errors.New("bot: version conflict")
	ErrInvalidState       = errors.New("bot: invalid state transition")
	ErrDuplicateActiveItem = errors.New("bot: active dedupe item already exists")
	ErrIrreversibleNeedsConfirm = errors.New("bot: irreversible action requires confirm token")
	ErrConfirmTokenInvalid = errors.New("bot: invalid or expired confirm token")
	ErrInvalidInput       = errors.New("bot: invalid input")
	ErrBusy               = errors.New("bot: subject busy")
	ErrForbidden          = errors.New("bot: forbidden")
)
