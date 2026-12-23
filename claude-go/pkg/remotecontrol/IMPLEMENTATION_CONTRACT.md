# pkg/remotecontrol 并行施工冻结契约（Wave 0 基线，禁止改动已冻结签名）

本目录由多个并行 git worktree 共同开发，最后合并进 `rc/integration`。为保证跨包合并零冲突、零类型漂移：

1. **严格只改/新建属于你的文件**（见任务提示词的“文件所有权”清单）。`contract.go`、`wire.go`、`hooks.go`、`IMPLEMENTATION_CONTRACT.md` 为 Wave 0 冻结文件，除发现编译级错误外不得修改；需要新增跨 WP 常量/类型时写在你自己的文件里并使用你包内的前缀（WP2: `Bus*`/`State*`/`replay*`/`ndjson*`；WP3: `turn*`/`Turn*`/`native*`/`Native*`；WP4: `broker*`/`pending*`/`bridge*`/`internal*`/`mcp*`；WP5: `http*`/`auth*`/`manager*`/`Manager*`/`registry*`/`lock*`/`adopt*`/`watchdog*`/`handoff*`；WP6: `cli*`/`ClaudeCLI*`/`supervisor*`/`Supervisor*`/`detached*`；WP7: `official*`/`Official*`/`remoteClient*`/`RemoteRC*`/`codecWebapp*`；WP9: `interop*`/`Interop*`/`rcTool*`/`RCTool*`）。
2. **所有测试辅助类型/函数必须带 WP 编号前缀**（例如 `wp2FakeClock`、`wp3StubRunner`、`wp4TestServer`），防止同包 `package remotecontrol` 合并时符号重名。Go 文件顶部不要写 `init()` 启动后台 goroutine（除了调用 `Register*` 注册工厂）。
3. **鉴权与安全红线**：
   - `X-RC-User` 头只承载**原始 userId**（不带 `user:` 前缀）；服务端计算 `ownerKey = "user:" + X-RC-User`。缺失/空白时 `proxy:webapp` 返回 400。
   - 绝不打印/日志/写盘任何 token、cookie、Authorization、`x-rc-token`、`.bridge.token` 内容。读 `claudeGoClient.ts` 等含默认令牌的文件时不要把原值复制到任何地方。
   - `/rc/*` 只接受 Header token（`Authorization: Bearer` 或 `X-Claude-Go-Token`），忽略/拒绝 query token（带 `?token=` 但未带 Header token 视为无凭证 → 401）。
4. **Go 构建与测试限流**：机器 16 核但常驻负载高，**禁止** `go test ./...` 或裸 `go build ./...` 并发跑多核。一律：
   - `go build -p 2 ./pkg/... ./cmd/...`（按需缩小到改动包）
   - `go test -p 2 -parallel 2 ./pkg/remotecontrol/...`（需要 `-race` 时也加 `-p 2 -parallel 2`）
   - 不在 `/tmp` 放大产物/worktree（tmpfs 吃内存）。worktree 都在 `/home/victor/rc-worktrees/`。
5. **提交纪律**：只在自己分支上 commit，不 push、不动 `vdocs`/`master`。commit message 末尾加 `Co-Authored-By: Claude Code <noreply@anthropic.com>`。

## 线协议（已由 `wire.go` 实现，直接用，不要各写一套）

- 普通帧（`seq > 0`）：
  - NDJSON 行：`{"seq":N,"msg":{...含 type...},"at":"RFC3339Nano"}\n`（`Frame.NDJSONLine()`）。
  - SSE：`id: <seq>\nevent: <msg.type>\ndata: {"seq":N,"msg":{...},"at":"..."}\n\n`（`Frame.SSEBytes()`）。
- 合成帧（`Frame{Seq:0, Synthetic:true, Type:"rc_gap"|"reset", Msg:{"type":..., ...}}`）：
  - SSE：`event: rc_gap\ndata: {"type":"rc_gap","from":...,"to":...,"missing":...}\n\n`（**无 `id:` 行**），reset 同理 `{"type":"reset","latestSeq":...}`。
  - **永不写 NDJSON、不占 seq、不更新 state.seq**。
- `GET /rc/events` 响应头：`Content-Type: text/event-stream; charset=utf-8`、`Cache-Control: no-cache, no-transform`、`X-Accel-Buffering: no`，`Connection: keep-alive`（TCP keepalive / `http.NewResponseController(w).Flush()` 每条事件后立即 Flush），首行可写 `retry: 2000\n\n`，心跳 15s `: hb\n\n`。连接不因 `turn_done` 关闭。
- 游标优先级：`Last-Event-ID` > `?from_sequence_num=` > `?after=`，均无 → 直播尾（`CursorFromRequest(r)`）。

## 各 WP 必须提供的导出构造函数/方法（精确签名，跨包直接调用）

### WP2（bus.go / state.go / replay.go）
```go
// dir = RC 状态根目录（例如 <StateDir>/remote-control），文件为 <dir>/<sessionID>.state.json 等。
func NewStateStore(dir, sessionID string) (*StateStore, error)
// *StateStore 实现 remotecontrol.Store（Dir() 返回 dir）。

func NewSessionBus(store Store, opts BusOptions) (*SessionBus, error)
// *SessionBus 实现 remotecontrol.Bus（ring 默认 2000、磁盘尾 4MB、5min 超龄、有界队列、慢客户端关闭不阻塞）。
// 启动时 seq = max(state.json 的 seq, NDJSON 尾部最后有效帧 seq)，并把 state.seq 高水位对齐（只增不减）；
// 半行损坏修复计数写回 state.Contract.DiscardedTail（累加）。
// Publish 内部串行化 seq 分配；先 AppendNDJSON 再更新 ring/listeners；同步节流更新 state.seq（至少高水位不丢）。
```

### WP4（pending.go / internal.go / bridge.go）
```go
func NewBroker(sessionID string, deps BrokerDeps) (Broker, error) // *Broker 具体类型可导出为 PendingBroker
// init() 必须 RegisterBrokerFactory：调 NewBroker。
// 持久化：每次 pending 新增/决议/超时，先 deps.Store.Update 更新 state.Pending 或 state.PendingQuestions（与 state.seq 不冲突，
// Store.Update 是字段级闭包合并，保留其他字段），成功后再 deps.Bus.Publish("permission_request"/...)。
// 超时计时以首次 CreatedAt + PermTimeout 为准（即便进程重启后 Store 里已有 pending，也用 CreatedAt 恢复剩余超时，
// 已过期立即 timeout 收尾并广播 permission_resolved{timeout:true}）。

type InternalServer struct { /* WP4 自有字段 */ }
func NewInternalServer(deps InternalServerDeps) *InternalServer
func (s *InternalServer) Start(ctx context.Context, port int) error // 绑 127.0.0.1:port（port=0 随机），异步 Serve，返回后即已监听
func (s *InternalServer) URL() string                                // "http://127.0.0.1:<port>"
func (s *InternalServer) Port() int
func (s *InternalServer) Close() error
// 路由：POST /internal/rc/permission、POST /internal/rc/ask、POST /internal/rc/ingest。
// Header x-rc-token 必须 subtle.ConstantTimeCompare 等于 deps.TokenFunc(sid)（请求体 sid 字段同时兼容 JSON "sessionId" 与 "sid"），
// 不符一律 401；非 POST 405；bridge 响应统一 HTTP 200 BridgeVerdict JSON（分片超时 FormatBridgeSliceRetry()）。
// 注意：permission 长轮询内部按 slice（默认 25s）分片即可；若超过 PermTimeout 未决，Broker 内部自己按 createdAt 超时收尾并返回 timeout verdict。

func RunMCPStdio(in io.Reader, out io.Writer, opts MCPServerOptions) error
func RunMCPServerCLI(args []string) int // cobra/CLI 调用入口：支持 --session、--bridge-url、--bridge-token、--token-file、--log 及同名 RC_* env
func NewHTTPInteractor(bridgeURL, sessionID, token string) tool.Interactor
// NewHTTPInteractor 给 native-detached 子进程内嵌引擎使用：Approve/Ask POST 到 /internal/rc/permission、/internal/rc/ask，
// 走与 bridge.go 相同的分片重试 + 连接错误 downtime 预算（预算内同 requestId 重试，拿到 HTTP 响应清零 downtime），ctx.Done 立即退出。
```

MCP stdio 精确契约（对齐 Claude Code 2.1.309 + `permissionMcp.mjs`）：
- serverInfo `{name:"rc",version:"1.0.0"}`，protocolVersion `"2024-11-05"`，capabilities `{tools:{}}`。
- `tools/list` 两个工具：`permission_prompt`（`inputSchema` 字段 `tool_name` 必填 string、`input` object、`tool_use_id` string）与 `ask_user_question`（`questions` 数组必填，每项 `question`+`options` 必填，`header`/`multiSelect` 可选，`options` 元素 `{label, description?}`）。
- **`permission_prompt` 返回必须恰好 1 个 `content` text 块，且不能有 `structuredContent`**：
  - allow: `text = {"behavior":"allow"}`（或 `{"behavior":"allow","updatedInput":...}` / 带 `updatedPermissions`）
  - deny: `text = {"behavior":"deny","message":"<截断2000字符理由>"}`
  - MCP tool result envelope 自身 `isError:false`。
- `ask_user_question` 返回单 text 块：`{"answers":[...]}` 或取消/超时 `{"cancelled":true,"message":"..."}`。
- notifications 不回包；ping → `{jsonrpc:"2.0",id:...,result:{}}`；未知 method 带 id → `-32601`。

### WP3（turn.go / runner.go / native.go / pkg/feishu/session_rc.go）
- `pkg/feishu/session_rc.go`：在 `*SessionManager` 上实现 `feishu/session_rc_types.go` 的 `RCStreamRunner` 全部 5 个方法（精确签名见该文件），并在 `session_rc.go` 加 `var _ RCStreamRunner = (*SessionManager)(nil)`。
  - `ReserveAndRunStream` 必须参考 `session_host.go` `Run`/`RunStream`（读源码确认无 Spec/内存 session 时如何按 Spec 创建或获取 session）确保**刚 `CreateIfAbsent`、尚未有任何消息历史的 sessionID 也能开跑**（session 不存在时按 `sm.specFor(id)` 建会话或走既有 `createSession` 路径，且 `IsNonInteractive` 维持会话原语义——为让 `tctx.Interactor` 分支生效，TurnController 用 `ov.Interactor` 即可，`orchestration.go` 判 `Interactor != nil` 优先于 `IsNonInteractive`）。
  - 原子占位在 `sess.mu` 下写 `reservedRunID`/`reservedAt`/`processing=true`，**不持锁**调 `beginSessionRun`；`endRun` 内部已调 `releaseReserved()`，defer 里只调 `SetProcessing(false)` 与 `endRun`，**绝不**调 `sm.ReleaseReservation`。
- `NewTurnController(sessionID string, deps TurnDeps) (TurnEngine, error)` + `init()` 调 `RegisterTurnEngineFactory`（幂等覆盖允许）。具体类型名 `TurnController`。
- `NewNativeRunner(deps RunnerDeps, cfg SessionConfig) (Runner, error)`（inprocess NativeRunner；`RunTurn` 构造 `RunOverrides`：`ov, _ := RunOverridesFromContext` 的基线上填 `ov.Interactor = deps.Broker`、`ov.Confirmation = deps.Broker.PreAuthChecker()`、`ov.AllowSubagentInteractor = cfg.SubagentApprovalOn()`，然后 `engine.WithRunOverrides(turnCtx, ov)`，调 `deps.SM.ReserveAndRunStream`；`deps.Broker.PreAuthChecker()` 的 allowRules 检查也由 Broker `Approve` 内部短路处理）+ `init()` 注册 `"native-inprocess"`。
- `TurnDeps` 中 `Broker` 由 WP5 用 `buildBroker` 建好传入；TurnController 在 `Ensure`/`Resume`/`PostMessage` 时也调 `deps.Broker.SyncAllowRules(state.AllowRules)` 保持同步。

### WP5（http.go / auth.go / registry.go / lock_unix.go / adopt.go / watchdog.go）
- `NewManager(deps ManagerDeps) (*Manager, error)`（具体类型 `Manager` 导出）：
  - 实现 `sessionapi.RCHost`：`HandleRC(w, r, sessionID, sub)`。
  - `RestoreAll(ctx context.Context)`：扫 `StateDir/*.state.json`，对每个会话按三档恢复（attach 存活 detached / 写 interrupted 档② / 空闲补配 runner 元数据）。
  - `Shutdown(ctx context.Context)`：对所有已加载会话 `Dispose(ctx, false)`（**绝不杀 detached runner**）并关内部桥 server、释放 flock。
  - `BridgeURL() string` / `BridgePort() int`。
  - `LocalTurnEngine(sessionID string) (TurnEngine, bool)`：返回已加载会话的 `TurnEngine`（供内部工具/测试用；不存在返回 false）。
  - `SessionIDs() []string`：列出已知会话 id。
- WP5 组装会话时创建 `Store`（`NewStateStore(deps.StateDir, sid)`）、`Bus`（`NewSessionBus`）、`Broker`（`buildBroker`），然后调 `buildTurnEngine(sid, turnDeps)` 建 `TurnEngine`（内部调用 `NewInternalServer` 时把 `IngestHandler` 指向 Manager 自己的 ingest 方法：先 `dispatchDetachedIngest` → 未处理则校验 `RunnerID` 与 `state.RunnerID`（若 state.RunnerID 非空且不匹配 → 丢弃计数）后 `Bus.Publish` 各 `Frames` 或把 `RawStdoutLines` 交 WP7 `codec_webapp`? 不必：RawStdoutLines 正常由 WP6 注册的 handler 消费）。

### WP6（claudecli.go / supervisor.go / native_detached.go）
- `RunSupervisorCLI(args []string) int`：支持 `rc-supervisor run --session <sid> --kind native|claude-cli --state-dir <dir> --bridge-url <url> [--runner-id <id>]`（main.go 挂 cobra 子命令 `rc-supervisor` 调它，也可允许把 `run` 作为 args[0]）。
- `init()` 注册 Runner 工厂：`"claude-cli"`（inprocess：supervisor 在同进程直接 spawn claude CLI 或 spawn 托管进程，销毁/Dispose(kill) 时结束子进程；选最稳的一种并保证 stdio stream-json + MCP 桥工作）、`"claude-cli-detached"`（spawn 脱离会话的 `claude-go rc-supervisor run` 进程，Setsid + 文件 stdio，返回代理 Runner）、`"native-detached"`（同上，`--kind native`）。`deps.AttachMeta != nil` 时不 spawn 新进程而是 attach 现有 pid（校验 `/proc/<pid>/stat` starttime == `meta.ProcessStartTime`），并支持 `ResumeTurn` 观察（若有）。
- 子命令 `rc-mcp-server` 由 orchestrator 在 main.go 挂给 WP4 的 `RunMCPServerCLI`；WP6 生成 `.mcp.json` 时 command 用 `deps.BinaryPath`（`os.Executable()`），args `["rc-mcp-server","--session",sid,"--bridge-url",bridgeURL,"--token-file",tokenFile]`（token-file 指向 `<sid>.bridge.token`，避免 token 出现在 `ps` argv 里！环境变量也只传 `RC_BRIDGE_URL`/`RC_SESSION_ID`/`RC_BRIDGE_TOKEN_FILE`）。

### WP7（codec_official.go / rcclient.go / codec_webapp.go）
- `OfficialStreamHandler` 注册：在 `codec_official.go` 写 `RegisterOfficialStreamHandler(handler)`（建议 handler 处理 `GET /rc/official/events/stream?...` 或路径后缀 `events/stream`，通过 `RegisterOfficialStreamHandler` 注册，WP5 在 `sub[0] == "official"` 时委托它，并在 `ManagerDeps.Config.OfficialEnvelopeEnabled == false` 时返回 404）。
- 官方信封独立 HTTP handler 导出供 main.go 挂在 `/v1/code/sessions/`（可选，开关 `OfficialEnvelopeEnabled` 打开时）：
  `func NewOfficialEnvelopeHandler(baseURLForSession func(sessionID string) string) http.Handler`（可简单返回一个 `http.Handler` 把 `/v1/code/sessions/{id}/events/stream` 路由到官方 SSE 编码）。若不需要额外依赖，直接实现 `ServeOfficialStream(w, r, sessionID)` 并让 `NewOfficialEnvelopeHandler()` 无参。为简单起见统一冻结：
  `func NewOfficialEnvelopeHandler() http.Handler`（无参；内部按 URL path 解析 sessionID，走本进程内已挂载会话/远端流——若需数据源由 main.go 或 WP7 自己绑定 `SetOfficialStreamSource(fn)`）。
- `RemoteRCClient`（路径 C，orchestrator 和 E2E 直接实例化）：
  ```go
  type RemoteRCClientOptions struct {
      BaseURL    string // webapp 根地址如 http://127.0.0.1:4000，或外部官方 RC base
      SessionID  string // 对端会话 id
      Token      string // webapp JWT 或官方端点 token（Header Bearer）
      AuthMode   string // "webapp"（默认：GET /api/sessions/{id}/remote/events + /remote/state + /remote/*；发消息 POST /api/sessions/{id}/messages body {content, role:"user", chatMode:"remote"}）；"claude-go"（直连 claude-go /api/sessions/{id}/rc/*：发消息 /rc/messages {text,turnKey}、审批 /rc/permission {id,allow,message}、回答 /rc/answer {id,answers}、打断 /rc/interrupt {mode}）；"official"
      LocalBus   Bus    // 非 nil 时把对端事件映射成 canonical 帧 Publish 进本地 Bus（remote_observed 包装或 canonical msg 直接发布）
      After      *uint64 // 初始游标（nil = 直播尾）
      OnFrame    func(ev map[string]any) // 每收到一条对端 SSE 帧回调（ev 为解析后的 data JSON map）
      OnStateReseed func(state map[string]any) // rc_gap{stale:true} 拉取 /state 后回调
      HTTPClient *http.Client
      Logf       func(string, ...any)
  }
  func NewRemoteRCClient(opts RemoteRCClientOptions) *RemoteRCClient
  func (c *RemoteRCClient) Start(ctx context.Context) error // 启动后台订阅 goroutine（立即返回，错误经 OnFrame{type:"error"} 或 Logf 报告；ctx 取消自动退出）
  func (c *RemoteRCClient) Close() error
  func (c *RemoteRCClient) PostMessage(ctx context.Context, text, turnKey string) (map[string]any, error)
  func (c *RemoteRCClient) Approve(ctx context.Context, id string, allow bool, message string) error
  func (c *RemoteRCClient) Answer(ctx context.Context, id string, answers json.RawMessage) error
  func (c *RemoteRCClient) Interrupt(ctx context.Context, mode string) error
  func (c *RemoteRCClient) LastSequenceNum() uint64
  ```
  行为要求：SSE `id:` 更新游标；断线自动重连带 `Last-Event-ID`（退避 ≤2s）；去重集合上限 1000（超出裁到 `lastSequenceNum-200`）；收到 `rc_gap` 且 `stale:true` 时 GET `/remote/state`（webapp 模式）并回调 `OnStateReseed`；投递/审批/回答/打断 POST 到对端对应 REST（webapp 模式：`/api/sessions/{id}/remote/messages`? 注意 webapp `remoteControl.ts` 发消息实际路由需看源码——若在 `routes/messages.ts` 或 `/remote/messages` 用 `curl`/Read 核实后选正确路由，并把 BaseURL 路由映射写清注释）。

### WP9（mcp_tools.go）
- `func RegisterRCTools(reg *tool.Registry, opts RCToolsOptions) error`（在 `mcp_tools.go` 定义，签名已冻结于 `hooks.go` 的 `RCToolsOptions`）。注册五个工具：`rc_sessions_list`、`rc_session_send`、`rc_session_wait`、`rc_session_approve`、`rc_session_interrupt`（工具 `Name()` 就用这五个字符串；说明文档里若写平台 MCP 别名不影响工具 Name()）。实现 `tool.Tool` 接口全部方法（含 `IsReadOnly`、`IsConcurrencySafe` 等——先 Read `pkg/tool/tool.go:52-100` 看完整接口方法清单！）。
- 调用方身份：取 `types.AppFromContext(ctx)` 且非 `claimed:` 前缀（或 `types.HasApp`? 读 `pkg/types/app.go` 确认）/ 服务端注入身份；拒绝模型在 input 里传 `callerAppId`（若 input 含非空 `callerAppId` 且与 ctx 身份不同，直接返回 IsError 拒绝）。
