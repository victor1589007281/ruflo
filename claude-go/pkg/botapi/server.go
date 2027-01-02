package botapi

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/botmetrics"
	"github.com/anthropic/claude-go/pkg/botstore"
)

// RuntimePort 是 botapi 对 botruntime.Runtime 的窄依赖（结构化类型自动满足，避免 import 具体包）。
type RuntimePort interface {
	Dispatch(ctx context.Context, userID string, req botcontract.DispatchRequest) (*botcontract.Run, botcontract.Subject, error)
	SteerOrSupplement(ctx context.Context, userID, subjectKey, text, mode string) (botcontract.ChatReceipt, error)
	ResumeForItem(ctx context.Context, userID, itemID string) (*botcontract.Run, error)
	RunSuperBotTurn(ctx context.Context, userID, userText string, contextKeys []string) (string, []botcontract.BotItem, []botcontract.ChatReceipt, error)
}

// SuperBotAttachmentsPort 是运行时可选的 Super Bot 多模态附件能力接口。
// 实现方 (botruntime.Runtime) 支持按模型能力校验附件并注入多模态内容块；
// 未实现的 fake/旧运行时在收到附件时明确 501，绝不静默丢附件。
type SuperBotAttachmentsPort interface {
	RunSuperBotTurnWithAttachments(ctx context.Context, userID, userText string, contextKeys []string, attachments []botcontract.ChatAttachment) (string, []botcontract.BotItem, []botcontract.ChatReceipt, error)
}

// OrchPort 是 botapi 对 botorch.Registry 的窄依赖。
type OrchPort interface {
	ObserveAll(ctx context.Context, userID string) []botcontract.SubjectObservation
	Detail(ctx context.Context, userID, subjectKey string) (*botcontract.SubjectDetail, error)
}

// ProjectorPort 是 botapi 对 botdesk.Projector 的窄依赖。
type ProjectorPort interface {
	Project(ctx context.Context, userID string) ([]botcontract.Subject, error)
}

// Deps 是 Server 的构造依赖（严格按契约 §4.5）。
type Deps struct {
	Store             *botstore.Store
	Runtime           RuntimePort
	Orch              OrchPort
	Projector         ProjectorPort
	Metrics           *botmetrics.Metrics
	Secret            string
	NonceCapacity     int
	DefaultModelAlias string
}

const activeWindow = 10 * time.Minute

type activeUserEntry struct {
	lastSeenNano atomic.Int64
}

// Server 实现超级桌面的 HTTP / SSE / HMAC / MCP / 动作域服务。
type Server struct {
	store             *botstore.Store
	rt                RuntimePort
	orch              OrchPort
	projector         ProjectorPort
	metrics           *botmetrics.Metrics
	secret            []byte
	nonceCap          int
	defaultModelAlias string

	nowFn func() time.Time

	noncesMu    sync.Mutex
	nonces      map[string]time.Time
	nonceLastGc time.Time

	knownUsers sync.Map // string(userID) -> *activeUserEntry

	mux     *http.ServeMux
	handler http.Handler

	bgOnce    sync.Once
	bgCancel  context.CancelFunc
	closeOnce sync.Once
	stopCh    chan struct{}

	chatTurnsMu       sync.Mutex
	chatTurns         map[string]chatTurnRecord
	chatTurnDBMu      sync.Mutex
	chatTurnsInitOnce sync.Once
	chatTurnsInitErr  error
	chatTurnsLastGC   time.Time

	asyncBusyMu sync.Mutex
	asyncBusy   map[string]bool

	sideDBMu sync.Mutex
	sideDB   *sql.DB
}

// New 构造 Server：Secret 少于 32 字节或 Store 为 nil 时立即 fail-closed 报错。
func New(d Deps) (*Server, error) {
	if len(d.Secret) < 32 {
		return nil, errors.New("botapi: HMAC secret must be at least 32 bytes")
	}
	if d.Store == nil {
		return nil, errors.New("botapi: Store must not be nil")
	}
	nonceCap := d.NonceCapacity
	if nonceCap <= 0 {
		nonceCap = 10000
	}
	model := d.DefaultModelAlias
	if model == "" {
		model = botcontract.DefaultModelAlias
	}
	s := &Server{
		store:             d.Store,
		rt:                d.Runtime,
		orch:              d.Orch,
		projector:         d.Projector,
		metrics:           d.Metrics,
		secret:            []byte(d.Secret),
		nonceCap:          nonceCap,
		defaultModelAlias: model,
		nowFn:             time.Now,
		nonces:            make(map[string]time.Time),
		stopCh:            make(chan struct{}),
		chatTurns:         make(map[string]chatTurnRecord),
		asyncBusy:         make(map[string]bool),
	}
	s.mux = s.buildMux()
	s.handler = s.recoverMiddleware(s.hmacMiddleware(s.trackActiveMiddleware(s.mux)))
	if err := s.ensureChatTurnsSchema(); err != nil {
		log.Printf("[botapi] init bot_chat_turns warning: %v", err)
	}
	return s, nil
}

// Mount 把 /api/bot/ 与 /api/desk/ 挂到外层 mux（不剥前缀，内部按完整路径匹配），并按契约懒启动后台投影。
func (s *Server) Mount(mux *http.ServeMux) {
	mux.Handle("/api/bot/", s.Handler())
	mux.Handle("/api/desk/", s.Handler())
	s.StartBackground(context.Background())
}

// Handler 返回带 HMAC 鉴权的完整 http.Handler。
func (s *Server) Handler() http.Handler {
	return s.handler
}

// StartBackground 幂等启动周期投影循环（每 2s 对近 10 分钟活跃用户执行 Project）。
func (s *Server) StartBackground(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	s.bgOnce.Do(func() {
		bgCtx, cancel := context.WithCancel(ctx)
		s.bgCancel = cancel
		go s.projectLoop(bgCtx)
	})
}

func (s *Server) projectLoop(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[botapi] projectLoop panic recovered: %v", r)
		}
	}()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.stopCh:
			return
		case now := <-ticker.C:
			cutoff := now.Add(-activeWindow).UnixNano()
			pruneCutoff := now.Add(-30 * time.Minute).UnixNano()
			var users []string
			s.knownUsers.Range(func(k, v any) bool {
				uid, _ := k.(string)
				ent, _ := v.(*activeUserEntry)
				if ent == nil {
					s.knownUsers.Delete(k)
					return true
				}
				last := ent.lastSeenNano.Load()
				if last < pruneCutoff {
					s.knownUsers.Delete(k)
					return true
				}
				if uid != "" && last >= cutoff {
					users = append(users, uid)
				}
				return true
			})
			for _, uid := range users {
				if ctx.Err() != nil {
					return
				}
				s.project(ctx, uid)
			}
		}
	}
}

// Close 停止 Server 的后台 goroutine（不关闭由调用方持有的 Store 与 Runtime）。
func (s *Server) Close() error {
	s.closeOnce.Do(func() {
		close(s.stopCh)
		if s.bgCancel != nil {
			s.bgCancel()
		}
		s.sideDBMu.Lock()
		if s.sideDB != nil {
			_ = s.sideDB.Close()
			s.sideDB = nil
		}
		s.sideDBMu.Unlock()
	})
	return nil
}

// RegisterActiveUser 记录一个活跃 userID，供后台周期投影使用。
func (s *Server) RegisterActiveUser(userID string) {
	if userID == "" {
		return
	}
	v, _ := s.knownUsers.LoadOrStore(userID, &activeUserEntry{})
	ent := v.(*activeUserEntry)
	ent.lastSeenNano.Store(s.now().UnixNano())
}

func (s *Server) registerActiveUser(userID string) {
	s.RegisterActiveUser(userID)
}

// project 安全调用 Projector.Project（带 recover 与超时保护）。
func (s *Server) project(ctx context.Context, userID string) (subs []botcontract.Subject, err error) {
	if s.projector == nil || userID == "" {
		return nil, nil
	}
	defer func() {
		if r := recover(); r != nil {
			err = errors.New("projector panic")
		}
	}()
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return s.projector.Project(cctx, userID)
}

func (s *Server) defaultModel() string {
	if s.defaultModelAlias != "" {
		return s.defaultModelAlias
	}
	return botcontract.DefaultModelAlias
}

func (s *Server) now() time.Time {
	if s.nowFn != nil {
		return s.nowFn()
	}
	return time.Now()
}

func (s *Server) trackActiveMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.registerActiveUser(userIDFromCtx(r.Context()))
		next.ServeHTTP(w, r)
	})
}

func (s *Server) recoverMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				log.Printf("[botapi] handler panic recovered: %v", rec)
				writeJSONStatus(w, http.StatusInternalServerError, botcontract.ErrorResponse{Error: "internal error", Code: "internal_error"})
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func writeJSONStatus(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func decodeJSONBody(r *http.Request, dst any) error {
	if r.Body == nil {
		return errors.New("empty body")
	}
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil {
		return err
	}
	return nil
}

func newID(prefix string) string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return prefix + "_" + hex.EncodeToString([]byte(time.Now().UTC().Format("150405.000000")))
	}
	return prefix + "_" + hex.EncodeToString(b[:])
}

func truncateRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	r := []rune(strings.TrimSpace(s))
	if len(r) <= max {
		return string(r)
	}
	return string(r[:max])
}

var apiSpeciesLabels = map[string]string{
	botcontract.SpeciesDog:      "边牧",
	botcontract.SpeciesOwl:      "猫头鹰",
	botcontract.SpeciesFox:      "赤狐",
	botcontract.SpeciesBee:      "蜜蜂",
	botcontract.SpeciesSquirrel: "松鼠",
	botcontract.SpeciesOtter:    "水獭",
	botcontract.SpeciesOctopus:  "章鱼",
	botcontract.SpeciesWolf:     "头狼",
}

func speciesLabelCN(species string) string {
	if l, ok := apiSpeciesLabels[species]; ok {
		return l
	}
	return species
}

func nonNilEvents(v []botcontract.Event) []botcontract.Event {
	if v == nil {
		return []botcontract.Event{}
	}
	return v
}
