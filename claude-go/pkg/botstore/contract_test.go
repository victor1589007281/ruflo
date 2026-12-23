package botstore

import (
	"context"
	"time"

	"github.com/anthropic/claude-go/pkg/botcontract"
)

// Compile-time exact signature verification against IMPL-CONTRACTS.md §3.
var _ func(path string) (*Store, error) = Open

type contractStoreMethods interface {
	Close() error
	Path() string
	MutateTx(ctx context.Context, userID string, fn func(tx *Tx) error) error
	CreateItem(ctx context.Context, userID string, it *botcontract.BotItem) (*botcontract.BotItem, bool, error)
	GetItem(ctx context.Context, userID, id string) (*botcontract.BotItem, error)
	ListItems(ctx context.Context, userID string, states []string) ([]botcontract.BotItem, error)
	UpdateItemState(ctx context.Context, userID, id string, expectVersion int64, state string, res *botcontract.Resolution) (*botcontract.BotItem, error)
	SnoozeItem(ctx context.Context, userID, id string, expectVersion int64, until time.Time) (*botcontract.BotItem, error)
	AnswerQuestionForItem(ctx context.Context, userID, itemID, optionID, answerText string, expectVersion int64, actor string) (*botcontract.Question, *botcontract.BotItem, error)
	OpenQuestionByRun(ctx context.Context, userID, runID string) (*botcontract.Question, error)
	CreateQuestion(ctx context.Context, userID string, q *botcontract.Question) error
	CreateRun(ctx context.Context, userID string, r *botcontract.Run) error
	UpdateRunState(ctx context.Context, userID, id, fromState, toState, reply, errText string) (bool, error)
	UpdateRun(ctx context.Context, userID, id string, patch botcontract.RunPatch) (*botcontract.Run, error)
	GetRun(ctx context.Context, userID, id string) (*botcontract.Run, error)
	ListRuns(ctx context.Context, userID, subjectKey string, states []string, limit int) ([]botcontract.Run, error)
	ListActiveRuns(ctx context.Context, userID string) ([]botcontract.Run, error)
	ActiveRunBySession(ctx context.Context, userID, sessionID string) (*botcontract.Run, error)
	EnqueueRunInput(ctx context.Context, userID string, in *botcontract.RunInput) error
	ConsumeRunInputs(ctx context.Context, userID, sessionID string) ([]botcontract.RunInput, error)
	ListRunInputs(ctx context.Context, userID, sessionID, state string) ([]botcontract.RunInput, error)
	UpsertSubjectSpec(ctx context.Context, userID string, sub botcontract.Subject) error
	UpsertSubjects(ctx context.Context, userID string, subs []botcontract.Subject) (int64, error)
	ListSubjects(ctx context.Context, userID string) ([]botcontract.Subject, error)
	AppendChat(ctx context.Context, userID string, m *botcontract.ChatMessage) (*botcontract.ChatMessage, error)
	ListChat(ctx context.Context, userID string, limit int, beforeSeq int64) ([]botcontract.ChatMessage, error)
	GetChat(ctx context.Context, userID, id string) (*botcontract.ChatMessage, error)
	GetLayout(ctx context.Context, userID string) (*botcontract.LayoutDoc, int64, error)
	SaveLayout(ctx context.Context, userID string, baseVersion int64, doc *botcontract.LayoutDoc) (int64, *botcontract.LayoutDoc, bool, error)
	GetFocus(ctx context.Context, userID string) (botcontract.FocusState, error)
	SetFocus(ctx context.Context, userID string, active bool, until *time.Time) (botcontract.FocusState, error)
	CreateWakeup(ctx context.Context, userID string, w *botcontract.Wakeup) error
	ListWakeups(ctx context.Context, userID string, from, to time.Time) ([]botcontract.Wakeup, error)
	EventsAfter(ctx context.Context, userID string, afterSeq int64, limit int) ([]botcontract.Event, error)
	LatestSeq(ctx context.Context, userID string) (int64, error)
	MinSeq(ctx context.Context) (int64, error)
	Bootstrap(ctx context.Context, userID string) (*botcontract.BootstrapData, int64, error)
	FindActionResult(ctx context.Context, userID, actionID string) (*botcontract.ActionResponse, error)
	SaveActionResult(ctx context.Context, userID, actionID, kind string, res *botcontract.ActionResponse) error
	CreateConfirmToken(ctx context.Context, userID, tokenPlain, actionHash, summary string, expiresAt time.Time) error
	ConsumeConfirmToken(ctx context.Context, userID, tokenPlain, actionHash string) error
}

type contractTxMethods interface {
	Event(eventType, entityID string, payload any) (int64, error)
	UpsertItem(it *botcontract.BotItem, expectVersion int64) error
	InsertChat(m *botcontract.ChatMessage) error
	UpsertRun(r *botcontract.Run) error
}

var (
	_ contractStoreMethods = (*Store)(nil)
	_ contractTxMethods    = (*Tx)(nil)
)
