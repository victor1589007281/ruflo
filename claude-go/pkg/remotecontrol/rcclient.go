package remotecontrol

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// rcclient.go — RemoteRCClient（路径 C）：订阅外部 RC SSE 并把事件镜像进本地 Bus（可选）。
//
// OnFrame 回调 ev 形态约定：
//   - webapp / claude-go 普通主帧：对端 data JSON `{seq, msg, at}` 中的 `msg` 浅拷贝，
//     并在副本上设置 `ev["seq"] = 外层 seq`（不改原 msg map；`ev["type"]` 为对端帧类型，
//     如 webapp 的 `permission_request` / `result` / `stream_event` 或 claude-go 的 canonical type）。
//   - official 普通主帧（client_event）：原始 canonical msg 的深拷贝（含原 canonical `type`，
//     不额外注入 `seq`，保证与 EncodeOfficialEnvelope 前的原始 msg reflect.DeepEqual 往返一致）。
//   - official control_response：
//       * 本包 EncodeOfficialEnvelope 产出（带 payload.event）→ 还原原 canonical msg（同往返约定）；
//       * 外部官方 control_response（无 payload.event）→ payload 原样拷贝（`type:"control_response"`、`request_id` 等）。
//   - official 未知 `payload.type`：payload 全字段浅/深拷贝原样透传（含所有未知字段，不丢键），
//     绝不 panic、绝不因此断连，并累加本地 `unknownCount`。
//   - 合成帧（服务端或本地合成的 `rc_gap` / `reset`）：平铺 map 拷贝（含 `type`），不带 `seq`，
//     绝不推进 `lastSequenceNum` 与重连 `Last-Event-ID` 游标。`rc_gap{stale:true}` 与 `reset` 还会触发
//     GET 对应模式 `/state`（2xx 且 JSON map 时回调 `OnStateReseed`）。
//   - `bridge-session` 首帧（无 seq 的会话握手元信息）不投递给 `OnFrame` 与 `LocalBus`，静默消费。
//
// 伪 result 过滤：`type=="result"` 且 `is_error != true` 且 `num_turns == 0` 且 `trim(result)==""`
// 且无 `local_command` → 视为 `--resume` 伪完成结果，只推进游标去重（避免后续跳号误报 rc_gap），
// 不回调 `OnFrame`、不写 `LocalBus`。

type RemoteRCClientOptions struct {
	BaseURL       string
	SessionID     string
	Token         string
	AuthMode      string
	LocalBus      Bus
	After         *uint64
	OnFrame       func(ev map[string]any)
	OnStateReseed func(state map[string]any)
	HTTPClient    *http.Client
	Logf          func(string, ...any)
}

type RemoteRCClient struct {
	opts       RemoteRCClientOptions
	baseURL    string
	mode       string // "webapp" | "claude-go" | "official"
	logf       func(format string, args ...any)
	streamHTTP *http.Client
	restHTTP   *http.Client

	ctx    context.Context
	cancel context.CancelFunc
	doneCh chan struct{}

	startMu     sync.Mutex
	started     bool
	closeOnce   sync.Once
	stopExtLink func() bool

	mu           sync.Mutex
	seen         map[uint64]struct{}
	lastSeq      uint64
	gapCoveredTo uint64

	unknownCount atomic.Uint64
	reseedSem    chan struct{}
	reseedWG     sync.WaitGroup
}

var (
	remoteClientMinBackoff = 200 * time.Millisecond
	remoteClientMaxBackoff = 2 * time.Second
)

const remoteClientMaxSSEEventBytes = 16 << 20 // 16MB 单事件缓冲上限

// remoteClientCanonicalTypes 本地 Bus 可直接以 canonical 类型 Publish 的类型集合。
var remoteClientCanonicalTypes = map[string]bool{
	MsgTurnStart:          true,
	MsgTextDelta:          true,
	MsgThinkingDelta:      true,
	MsgToolStart:          true,
	MsgToolDelta:          true,
	MsgToolDone:           true,
	MsgAssistantMessage:   true,
	MsgTurnDone:           true,
	MsgPermissionRequest:  true,
	MsgPermissionResolved: true,
	MsgQuestionRequest:    true,
	MsgQuestionResolved:   true,
	MsgInterrupted:        true,
	MsgTurnInterruptAck:   true,
	MsgActivity:           true,
	MsgTaskStarted:        true,
	MsgTaskProgress:       true,
	MsgTaskNotification:   true,
	MsgResumed:            true,
	MsgConfigApplied:      true,
	MsgError:              true,
	MsgTurnQueued:         true,
	MsgInjectAccepted:     true,
	MsgInterruptDismissed: true,
	MsgSteerConsumed:      true,
}

func NewRemoteRCClient(opts RemoteRCClientOptions) *RemoteRCClient {
	mode := strings.ToLower(strings.TrimSpace(opts.AuthMode))
	switch mode {
	case "claude-go", "official":
	default:
		mode = "webapp"
	}

	streamHTTP := &http.Client{Timeout: 0}
	restHTTP := &http.Client{Timeout: 30 * time.Second}
	if opts.HTTPClient != nil {
		// 复制 client 值而非修改调用方共享的 opts.HTTPClient（防并发 race）。
		sc := *opts.HTTPClient
		sc.Timeout = 0 // SSE 长连接不能带整体 Timeout，仅靠 ctx 取消。
		streamHTTP = &sc
		rc := *opts.HTTPClient
		restHTTP = &rc
	}

	ctx, cancel := context.WithCancel(context.Background())
	c := &RemoteRCClient{
		opts:       opts,
		baseURL:    strings.TrimRight(opts.BaseURL, "/"),
		mode:       mode,
		streamHTTP: streamHTTP,
		restHTTP:   restHTTP,
		ctx:        ctx,
		cancel:     cancel,
		doneCh:     make(chan struct{}),
		seen:       make(map[uint64]struct{}),
		reseedSem:  make(chan struct{}, 1),
	}
	c.logf = func(format string, args ...any) {
		if opts.Logf == nil {
			return
		}
		msg := fmt.Sprintf(format, args...)
		msg = remoteClientRedactSecrets(msg, opts.Token, 300)
		opts.Logf("%s", msg)
	}
	return c
}

func (c *RemoteRCClient) Start(ctx context.Context) error {
	c.startMu.Lock()
	if c.started {
		c.startMu.Unlock()
		return nil
	}
	if strings.TrimSpace(c.baseURL) == "" {
		c.startMu.Unlock()
		return errors.New("remoteClient: BaseURL must not be empty")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	c.stopExtLink = context.AfterFunc(ctx, c.cancel)
	c.started = true
	c.startMu.Unlock()

	go c.run()
	return nil
}

func (c *RemoteRCClient) Close() error {
	c.closeOnce.Do(func() {
		c.cancel()
	})
	c.startMu.Lock()
	started := c.started
	done := c.doneCh
	c.startMu.Unlock()

	if started {
		timer := time.NewTimer(2 * time.Second)
		defer timer.Stop()
		select {
		case <-done:
		case <-timer.C:
		}
	}
	return nil
}

func (c *RemoteRCClient) LastSequenceNum() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastSeq
}

func (c *RemoteRCClient) run() {
	defer func() {
		c.cancel()
		c.reseedWG.Wait()
		if c.stopExtLink != nil {
			c.stopExtLink()
		}
		close(c.doneCh)
	}()

	backoff := remoteClientMinBackoff
	for c.ctx.Err() == nil {
		gotFrame, err := c.connectOnce(c.ctx)
		if c.ctx.Err() != nil {
			return
		}
		if err != nil {
			c.logf("remoteClient: sse disconnected (%v)", err)
		}
		if gotFrame {
			backoff = remoteClientMinBackoff
		}
		delay := backoff
		timer := time.NewTimer(delay)
		select {
		case <-c.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if !gotFrame {
			backoff *= 2
			if backoff > remoteClientMaxBackoff {
				backoff = remoteClientMaxBackoff
			}
		} else {
			backoff = remoteClientMinBackoff
		}
	}
}

func (c *RemoteRCClient) escSessionID() string {
	return url.PathEscape(c.opts.SessionID)
}

// remoteClientCursor 计算重连游标：lastSeq > 0 用 lastSeq；否则若初始 After != nil 用 *After。
func (c *RemoteRCClient) currentCursor() *uint64 {
	c.mu.Lock()
	lastSeq := c.lastSeq
	c.mu.Unlock()
	if lastSeq > 0 {
		v := lastSeq
		return &v
	}
	if c.opts.After != nil {
		v := *c.opts.After
		return &v
	}
	return nil
}

func (c *RemoteRCClient) buildSSEURL(cursor *uint64) string {
	var u string
	switch c.mode {
	case "claude-go":
		u = c.baseURL + "/api/sessions/" + c.escSessionID() + "/rc/events"
	case "official":
		u = c.baseURL + "/v1/code/sessions/" + c.escSessionID() + "/events/stream"
	default:
		u = c.baseURL + "/api/sessions/" + c.escSessionID() + "/remote/events"
	}
	if cursor != nil && c.mode == "official" {
		q := url.Values{}
		q.Set("from_sequence_num", strconv.FormatUint(*cursor, 10))
		u += "?" + q.Encode()
	}
	return u
}

func (c *RemoteRCClient) applyAuthHeaders(h http.Header) {
	if c.opts.Token != "" {
		h.Set("Authorization", "Bearer "+c.opts.Token)
	}
	if c.mode == "official" {
		h.Set("anthropic-version", "2023-06-01")
	}
}

func (c *RemoteRCClient) connectOnce(ctx context.Context) (bool, error) {
	cursor := c.currentCursor()
	u := c.buildSSEURL(cursor)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return false, err
	}
	c.applyAuthHeaders(req.Header)
	req.Header.Set("Accept", "text/event-stream")
	if cursor != nil {
		req.Header.Set("Last-Event-ID", strconv.FormatUint(*cursor, 10))
	}

	resp, err := c.streamHTTP.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return false, fmt.Errorf("sse HTTP status %d", resp.StatusCode)
	}
	return remoteClientParseSSE(resp.Body, remoteClientMaxSSEEventBytes, c.handleSSEEvent)
}

// remoteClientParseSSE 逐行解析 SSE 流（兼容 \n 与 \r\n，注释忽略，多行 data 用 \n 拼接）。
// 返回是否至少 dispatch 过一个含 data 的事件。
func remoteClientParseSSE(r io.Reader, maxEventBytes int, emit func(evType, data, id string)) (bool, error) {
	if maxEventBytes <= 0 {
		maxEventBytes = remoteClientMaxSSEEventBytes
	}
	br := bufio.NewReaderSize(r, 64*1024)
	var dataLines []string
	evType := ""
	blockID := ""
	lastEventID := ""
	size := 0
	tooBig := false
	gotAny := false

	dispatch := func() {
		if !tooBig && len(dataLines) > 0 {
			id := blockID
			if id == "" {
				id = lastEventID
			}
			emit(evType, strings.Join(dataLines, "\n"), id)
			gotAny = true
		}
		dataLines = nil
		evType = ""
		blockID = ""
		size = 0
		tooBig = false
	}

	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			s := string(line)
			s = strings.TrimSuffix(s, "\n")
			s = strings.TrimSuffix(s, "\r")
			if s == "" {
				dispatch()
			} else if strings.HasPrefix(s, ":") {
				// 注释/心跳忽略。
			} else {
				field := s
				value := ""
				if idx := strings.IndexByte(s, ':'); idx >= 0 {
					field = s[:idx]
					value = s[idx+1:]
					if strings.HasPrefix(value, " ") {
						value = value[1:]
					}
				}
				switch field {
				case "data":
					size += len(value) + 1
					if size > maxEventBytes {
						tooBig = true
						dataLines = nil
					} else if !tooBig {
						dataLines = append(dataLines, value)
					}
				case "event":
					if !tooBig {
						evType = value
					}
				case "id":
					if !strings.ContainsRune(value, 0) {
						lastEventID = value
						blockID = value
					}
				case "retry":
					// 忽略服务端 retry 提示，重连退避固定 200ms 起步翻倍至 2s。
				}
			}
		}
		if err != nil {
			return gotAny, err
		}
	}
}

func (c *RemoteRCClient) handleSSEEvent(evName, data, sseID string) {
	if c.ctx.Err() != nil {
		return
	}
	trimmed := strings.TrimSpace(data)
	if trimmed == "" {
		return
	}
	var raw map[string]any
	if err := json.Unmarshal([]byte(trimmed), &raw); err != nil || raw == nil {
		c.logf("remoteClient: skip non-JSON SSE event (len=%d)", len(data))
		return
	}

	// 官方信封：含 payload map 且（含 sequence_num 或 official 模式含 event_type）。
	if payload, ok := raw["payload"].(map[string]any); ok &&
		(raw["sequence_num"] != nil || (c.mode == "official" && raw["event_type"] != nil)) {
		c.handleOfficialPayload(payload, raw["sequence_num"])
		return
	}

	// {seq, msg:{...}, at} 包装。
	if msg, ok := raw["msg"].(map[string]any); ok {
		ev := officialShallowCopyMap(msg)
		typ, _ := ev["type"].(string)
		if typ == SyntheticRCGap || typ == SyntheticReset {
			c.handleSynthetic(typ, ev)
			return
		}
		seq := uint64(0)
		if v, exists := raw["seq"]; exists {
			seq, _ = officialUint64FromAny(v)
		}
		if seq == 0 {
			if v, exists := ev["seq"]; exists {
				seq, _ = officialUint64FromAny(v)
			}
		}
		if seq == 0 && sseID != "" {
			seq, _ = officialParseUintString(sseID)
		}
		if seq > 0 {
			if !c.acceptMainSeq(seq) {
				return
			}
			if remoteClientIsPseudoResult(ev) {
				return
			}
			ev["seq"] = seq
		} else if remoteClientIsPseudoResult(ev) {
			return
		}
		c.deliverBusiness(ev)
		return
	}

	// 平铺帧（含合成 rc_gap / reset / bridge-session / 直接平铺业务帧）。
	typ, _ := raw["type"].(string)
	if typ == "bridge-session" || evName == "bridge-session" {
		// 会话握手元信息不当作业务帧投递。
		return
	}
	ev := officialShallowCopyMap(raw)
	if typ == "" && evName != "" && evName != "message" && evName != "client_event" && evName != "control_response" {
		typ = evName
		ev["type"] = evName
	}
	if typ == SyntheticRCGap || typ == SyntheticReset {
		c.handleSynthetic(typ, ev)
		return
	}
	seq := uint64(0)
	if v, exists := ev["seq"]; exists {
		seq, _ = officialUint64FromAny(v)
	}
	if seq == 0 && sseID != "" {
		seq, _ = officialParseUintString(sseID)
	}
	if seq > 0 {
		if !c.acceptMainSeq(seq) {
			return
		}
		if remoteClientIsPseudoResult(ev) {
			return
		}
		if _, exists := ev["seq"]; !exists {
			ev["seq"] = seq
		}
	} else if remoteClientIsPseudoResult(ev) {
		return
	}
	c.deliverBusiness(ev)
}

func (c *RemoteRCClient) handleOfficialPayload(payload map[string]any, rawSeq any) {
	msg, known := officialDecodePayload(payload)
	if !known {
		c.unknownCount.Add(1)
	}
	msgType, _ := msg["type"].(string)
	if known && (msgType == SyntheticRCGap || msgType == SyntheticReset) {
		c.handleSynthetic(msgType, msg)
		return
	}

	seq := uint64(0)
	if rawSeq != nil {
		seq, _ = officialUint64FromAny(rawSeq)
	}
	if seq > 0 {
		if !c.acceptMainSeq(seq) {
			return
		}
		if remoteClientIsPseudoResult(msg) {
			return
		}
	} else if remoteClientIsPseudoResult(msg) {
		return
	}
	c.deliverBusiness(msg)
}

// acceptMainSeq 去重并推进单调 lastSeq；若发现未覆盖跳号返回本地合成 rc_gap（在 deliverBusiness 前先投递）。
func (c *RemoteRCClient) acceptMainSeq(seq uint64) bool {
	var gap map[string]any
	c.mu.Lock()
	if _, dup := c.seen[seq]; dup || (c.lastSeq > 0 && seq <= c.lastSeq) {
		c.mu.Unlock()
		return false
	}
	prev := c.lastSeq
	if prev > 0 && seq > prev+1 && seq-1 > c.gapCoveredTo {
		gap = map[string]any{
			"type":    SyntheticRCGap,
			"from":    prev + 1,
			"to":      seq - 1,
			"missing": seq - prev - 1,
		}
	}
	c.seen[seq] = struct{}{}
	if seq > c.lastSeq {
		c.lastSeq = seq
	}
	if c.gapCoveredTo > 0 && c.lastSeq > c.gapCoveredTo {
		c.gapCoveredTo = 0
	}
	// 去重集合上限 1000：超出裁剪到 lastSequenceNum-200。
	if len(c.seen) > 1000 {
		floor := uint64(0)
		if c.lastSeq > 200 {
			floor = c.lastSeq - 200
		}
		for k := range c.seen {
			if k < floor {
				delete(c.seen, k)
			}
		}
	}
	c.mu.Unlock()

	if gap != nil {
		c.deliverSyntheticLocal(gap)
	}
	return true
}

func (c *RemoteRCClient) handleSynthetic(gapType string, ev map[string]any) {
	if c.ctx.Err() != nil {
		return
	}
	if gapType == SyntheticRCGap {
		if toVal, ok := officialUint64FromAny(ev["to"]); ok && toVal > 0 {
			c.mu.Lock()
			if toVal > c.gapCoveredTo {
				c.gapCoveredTo = toVal
			}
			c.mu.Unlock()
		}
		if stale, ok := ev["stale"].(bool); ok && stale {
			c.triggerStateReseed()
		}
	}
	if gapType == SyntheticReset {
		c.triggerStateReseed()
	}
	c.deliverSyntheticLocal(ev)
}

func (c *RemoteRCClient) deliverSyntheticLocal(ev map[string]any) {
	if c.ctx.Err() != nil {
		return
	}
	gapType, _ := ev["type"].(string)
	if gapType == "" {
		gapType = SyntheticRCGap
	}
	flat := officialShallowCopyMap(ev)
	delete(flat, "seq")
	delete(flat, "sequence_num")
	flat["type"] = gapType

	if c.opts.OnFrame != nil && c.ctx.Err() == nil {
		c.opts.OnFrame(officialShallowCopyMap(flat))
	}
	if c.opts.LocalBus != nil {
		fields := officialShallowCopyMap(flat)
		delete(fields, "type")
		c.opts.LocalBus.PublishSynthetic(gapType, fields)
	}
}

func (c *RemoteRCClient) deliverBusiness(ev map[string]any) {
	if c.ctx.Err() != nil {
		return
	}
	if c.opts.OnFrame != nil && c.ctx.Err() == nil {
		c.opts.OnFrame(ev)
	}
	if c.opts.LocalBus != nil {
		typ, _ := ev["type"].(string)
		var err error
		if remoteClientCanonicalTypes[typ] {
			fields := officialShallowCopyMap(ev)
			delete(fields, "type")
			delete(fields, "seq")
			_, err = c.opts.LocalBus.Publish(typ, fields)
		} else {
			dataCopy := officialShallowCopyMap(ev)
			_, err = c.opts.LocalBus.Publish("remote_observed", map[string]any{
				"remoteType": typ,
				"data":       dataCopy,
			})
		}
		if err != nil {
			c.logf("remoteClient: local bus publish failed: %v", err)
		}
	}
}

func (c *RemoteRCClient) triggerStateReseed() {
	// 合并并发 reseed（最多一个在途）。
	select {
	case c.reseedSem <- struct{}{}:
	default:
		return
	}
	c.reseedWG.Add(1)
	go func() {
		defer c.reseedWG.Done()
		defer func() { <-c.reseedSem }()
		if c.ctx.Err() != nil {
			return
		}
		ctx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
		defer cancel()

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.stateURL(), nil)
		if err != nil {
			return
		}
		c.applyAuthHeaders(req.Header)
		req.Header.Set("Accept", "application/json")

		resp, err := c.restHTTP.Do(req)
		if err != nil {
			c.logf("remoteClient: state reseed request failed: %v", err)
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			c.logf("remoteClient: state reseed HTTP %d", resp.StatusCode)
			return
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		if err != nil {
			return
		}
		var m map[string]any
		if err := json.Unmarshal(body, &m); err != nil || m == nil {
			c.logf("remoteClient: state reseed non-object JSON")
			return
		}
		if c.opts.OnStateReseed != nil && c.ctx.Err() == nil {
			c.opts.OnStateReseed(m)
		}
	}()
}

func (c *RemoteRCClient) stateURL() string {
	switch c.mode {
	case "claude-go":
		return c.baseURL + "/api/sessions/" + c.escSessionID() + "/rc/state"
	case "official":
		return c.baseURL + "/v1/code/sessions/" + c.escSessionID()
	default:
		return c.baseURL + "/api/sessions/" + c.escSessionID() + "/remote/state"
	}
}

// ─── REST 方法 ───────────────────────────────────────────────────────────────

func (c *RemoteRCClient) PostMessage(ctx context.Context, text, turnKey string) (map[string]any, error) {
	var path string
	body := map[string]any{}
	switch c.mode {
	case "claude-go":
		path = "/api/sessions/" + c.escSessionID() + "/rc/messages"
		body["text"] = text
		if turnKey != "" {
			body["turnKey"] = turnKey
		}
	case "official":
		// 适配层约定：官方公共面只还原了 GET SSE，POST /events 是我们自定义的客户端投递适配路径。
		path = "/v1/code/sessions/" + c.escSessionID() + "/events"
		payload := map[string]any{
			"type":    "client_event",
			"subtype": "user_message",
			"text":    text,
		}
		if turnKey != "" {
			payload["turnKey"] = turnKey
		}
		body["event_type"] = "client_event"
		body["payload"] = payload
	default: // webapp
		// 已核对 webapp routes/remoteControl.ts：发消息复用 POST /api/sessions/:id/messages + chatMode:'remote'。
		path = "/api/sessions/" + c.escSessionID() + "/messages"
		body["content"] = text
		body["role"] = "user"
		body["chatMode"] = "remote"
		if turnKey != "" {
			body["turnKey"] = turnKey
		}
		return c.doREST(ctx, http.MethodPost, path, body)
	}
	return c.doREST(ctx, http.MethodPost, path, body)
}

func (c *RemoteRCClient) Approve(ctx context.Context, id string, allow bool, message string) error {
	var path string
	body := map[string]any{}
	switch c.mode {
	case "claude-go":
		path = "/api/sessions/" + c.escSessionID() + "/rc/permission"
		body["id"] = id
		body["allow"] = allow
		if message != "" {
			body["message"] = message
		}
	case "official":
		// 适配层构造的官方 control_response 信封（POST /events 为适配约定）。
		path = "/v1/code/sessions/" + c.escSessionID() + "/events"
		behavior := "deny"
		if allow {
			behavior = "allow"
		}
		payload := map[string]any{
			"type":       "control_response",
			"subtype":    "permission",
			"request_id": id,
			"behavior":   behavior,
		}
		if message != "" {
			payload["message"] = message
		}
		body["event_type"] = "control_response"
		body["payload"] = payload
	default: // webapp
		path = "/api/sessions/" + c.escSessionID() + "/remote/permission"
		body["id"] = id
		body["allow"] = allow
		if message != "" {
			body["message"] = message
		}
	}
	_, err := c.doREST(ctx, http.MethodPost, path, body)
	return err
}

func (c *RemoteRCClient) Answer(ctx context.Context, id string, answers json.RawMessage) error {
	arr, err := remoteClientNormalizeAnswers(answers)
	if err != nil {
		return err
	}
	var path string
	var body map[string]any
	switch c.mode {
	case "claude-go":
		path = "/api/sessions/" + c.escSessionID() + "/rc/answer"
		body = map[string]any{"id": id, "answers": arr}
	case "official":
		// 适配层构造的官方 control_response 信封（POST /events 为适配约定）。
		path = "/v1/code/sessions/" + c.escSessionID() + "/events"
		body = map[string]any{
			"event_type": "control_response",
			"payload": map[string]any{
				"type":       "control_response",
				"subtype":    "question",
				"request_id": id,
				"answers":    arr,
			},
		}
	default: // webapp
		path = "/api/sessions/" + c.escSessionID() + "/remote/answer"
		body = map[string]any{"id": id, "answers": arr}
	}
	_, err = c.doREST(ctx, http.MethodPost, path, body)
	return err
}

func (c *RemoteRCClient) Interrupt(ctx context.Context, mode string) error {
	modeOrStop := mode
	if strings.TrimSpace(modeOrStop) == "" {
		modeOrStop = "stop"
	}
	var path string
	var body map[string]any
	switch c.mode {
	case "claude-go":
		path = "/api/sessions/" + c.escSessionID() + "/rc/interrupt"
		body = map[string]any{"mode": modeOrStop}
	case "official":
		// 适配层构造的官方 control_response 信封（POST /events 为适配约定）。
		path = "/v1/code/sessions/" + c.escSessionID() + "/events"
		body = map[string]any{
			"event_type": "control_response",
			"payload": map[string]any{
				"type":    "control_response",
				"subtype": "interrupt",
				"mode":    modeOrStop,
			},
		}
	default: // webapp
		path = "/api/sessions/" + c.escSessionID() + "/remote/interrupt"
		body = map[string]any{"mode": modeOrStop}
	}
	_, err := c.doREST(ctx, http.MethodPost, path, body)
	return err
}

func (c *RemoteRCClient) doREST(ctx context.Context, method, path string, body map[string]any) (map[string]any, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	// 包装 30s 超时，同时响应调用方 ctx 与本客户端 Close() 取消。
	rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	stopLink := context.AfterFunc(c.ctx, cancel)
	defer stopLink()

	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(rctx, method, c.baseURL+path, reader)
	if err != nil {
		return nil, err
	}
	c.applyAuthHeaders(req.Header)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.restHTTP.Do(req)
	if err != nil {
		return nil, errors.New("remoteClient: " + method + " request failed: " + remoteClientRedactSecrets(err.Error(), c.opts.Token, 200))
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := remoteClientRedactSecrets(string(raw), c.opts.Token, 300)
		return nil, fmt.Errorf("remoteClient: %s %s -> HTTP %d: %s", method, path, resp.StatusCode, snippet)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return map[string]any{"ok": true, "status": resp.StatusCode}, nil
	}
	var out map[string]any
	if err := json.Unmarshal(trimmed, &out); err != nil || out == nil {
		return map[string]any{"ok": true, "status": resp.StatusCode}, nil
	}
	return out, nil
}

// remoteClientNormalizeAnswers 归一化 answers 为 JSON 数组 RawMessage：
// 校验 json.Valid；解包 {"answers": [...]} 外壳或字符串包裹的数组；最终非 '[' 开头报错。
func remoteClientNormalizeAnswers(raw json.RawMessage) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || !json.Valid(trimmed) {
		return nil, errors.New("remoteClient: answers must be valid JSON")
	}
	for i := 0; i < 6; i++ {
		switch trimmed[0] {
		case '[':
			var arr []any
			if err := json.Unmarshal(trimmed, &arr); err != nil {
				return nil, errors.New("remoteClient: answers array decode failed")
			}
			return json.RawMessage(trimmed), nil
		case '{':
			var m map[string]json.RawMessage
			if err := json.Unmarshal(trimmed, &m); err != nil {
				return nil, errors.New("remoteClient: answers object decode failed")
			}
			inner, ok := m["answers"]
			if !ok {
				return nil, errors.New("remoteClient: answers object missing answers key")
			}
			trimmed = bytes.TrimSpace(inner)
			if len(trimmed) == 0 || !json.Valid(trimmed) {
				return nil, errors.New("remoteClient: inner answers invalid")
			}
			continue
		case '"':
			var s string
			if err := json.Unmarshal(trimmed, &s); err != nil {
				return nil, errors.New("remoteClient: answers string decode failed")
			}
			trimmed = bytes.TrimSpace([]byte(s))
			if len(trimmed) == 0 || !json.Valid(trimmed) {
				return nil, errors.New("remoteClient: unquoted answers invalid JSON")
			}
			continue
		default:
			return nil, errors.New("remoteClient: answers must be a JSON array")
		}
	}
	return nil, errors.New("remoteClient: answers nesting too deep or not an array")
}

func remoteClientIsPseudoResult(ev map[string]any) bool {
	typ, _ := ev["type"].(string)
	if typ != "result" {
		return false
	}
	if b, ok := ev["is_error"].(bool); ok && b {
		return false
	}
	if b, ok := ev["isError"].(bool); ok && b {
		return false
	}
	nt := 0
	if v, exists := ev["num_turns"]; exists {
		if n, ok := officialUint64FromAny(v); ok {
			nt = int(n)
		} else if f, ok := v.(float64); ok {
			nt = int(f)
		} else if i, ok := v.(int); ok {
			nt = i
		}
	} else if v, exists := ev["numTurns"]; exists {
		if f, ok := v.(float64); ok {
			nt = int(f)
		} else if i, ok := v.(int); ok {
			nt = i
		}
	}
	if nt != 0 {
		return false
	}
	resStr, _ := ev["result"].(string)
	if strings.TrimSpace(resStr) != "" {
		return false
	}
	if v, exists := ev["local_command"]; exists && v != nil {
		return false
	}
	if v, exists := ev["localCommand"]; exists && v != nil {
		return false
	}
	return true
}

func remoteClientRedactSecrets(s, token string, maxLen int) string {
	if token != "" {
		s = strings.ReplaceAll(s, token, "***")
	}
	// 兜底清理形如 token=xxx 的 query 片段。
	for {
		idx := strings.Index(strings.ToLower(s), "token=")
		if idx < 0 {
			break
		}
		end := idx + len("token=")
		for end < len(s) && s[end] != '&' && s[end] != ' ' && s[end] != '\n' && s[end] != '\t' {
			end++
		}
		s = s[:idx] + "token=***" + s[end:]
	}
	r := []rune(s)
	if maxLen > 0 && len(r) > maxLen {
		s = string(r[:maxLen])
	}
	return s
}
