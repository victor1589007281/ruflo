package botorch

import (
	"context"

	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/botstore"
	"github.com/anthropic/claude-go/pkg/sessionapi"
)

// SubjectAdapter 是 4 类桌面主体（bot / claude_session / agent / workflow）的统一观测与交互接口。
type SubjectAdapter interface {
	Kind() string // "bot" | "claude_session" | "workflow" | "agent"
	Observe(ctx context.Context, userID string) ([]botcontract.SubjectObservation, error)
	SteerOrSupplement(ctx context.Context, subjectKey, text string) (botcontract.ChatReceipt, error)
	Detail(ctx context.Context, subjectKey string) (*botcontract.SubjectDetail, error)
}

// RuntimePort 由 *botruntime.Runtime 满足（结构化接口解耦，botorch 不 import botruntime）。
type RuntimePort interface {
	Dispatch(ctx context.Context, userID string, req botcontract.DispatchRequest) (*botcontract.Run, botcontract.Subject, error)
	SteerOrSupplement(ctx context.Context, userID, subjectKey, text, mode string) (botcontract.ChatReceipt, error)
}

// Deps 是编排注册表的外部依赖；Host / Exec / Runtime / ObserveExtra 均允许为 nil。
type Deps struct {
	Store        *botstore.Store
	Host         sessionapi.Host            // 可 nil
	Exec         sessionapi.SessionExecutor // 可 nil
	Runtime      RuntimePort                // 可 nil
	ObserveExtra func(ctx context.Context, userID string) []botcontract.SubjectObservation // 可选外部 agent/workflow 观测源
}
