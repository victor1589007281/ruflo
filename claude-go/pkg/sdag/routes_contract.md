# SDAG Frozen Routes & Semantics Contract (v1)

All WPs treat this file, `api_types.go`, `contracts.go`, `spec_schema.json` as immutable.

## 1. HTTP mounts (claude-go wiki API mux, e.g. `:18089`)

`main.go` mounts `NewHTTPHandler(svc)` at BOTH `/api/sdag/` (outer `httpauth` middleware requires webapp Bearer token)
and `/sdag-tools/` (outside `httpauth` `ProtectPrefixes`; handler MUST enforce `RemoteAddr` is loopback `127.0.0.1`/`::1`).

### `/api/sdag/*` (authenticated by outer httpauth; webapp proxies with `X-App-Id: webapp`)

| Method | Path | Request JSON | Success 200 JSON | Error |
|---|---|---|---|---|
| POST | `/api/sdag/validate` | `ValidateRequest` (`{spec, modelOverrides?}`) | `ValidateResponse` (`{valid, errors?, normalizedPreview?}`) — HTTP 200 even when `valid=false` | 400 only on malformed envelope |
| POST | `/api/sdag/runs` | `StartRunRequest` (`{spec, params?, modelOverrides?, resolvedCoordinator, resolvedNodes}`) | `StartRunResponse` (`{runId, coordinatorSessionId, status}`) (201 or 200) | 400 `model_required`/`model_unknown`/`invalid_spec`, 409 conflict |
| GET | `/api/sdag/runs?status=` | — | `{"runs": [RunSummary...]}` (array also acceptable? NO: always object `{"runs":[...]}`) | — |
| GET | `/api/sdag/runs/{runId}` | — | Full `DagRunState` JSON directly (top-level `version`, `nodes`, etc.) | 404 `run_not_found` |
| POST | `/api/sdag/runs/{runId}/pause` | `{}` or `{"reason"}` | Full `DagRunState` | 404 / 409 |
| POST | `/api/sdag/runs/{runId}/resume` | `{}` | Full `DagRunState` | 404 / 409 |
| POST | `/api/sdag/runs/{runId}/cancel` | `{}` | Full `DagRunState` | 404 / 409 |
| POST | `/api/sdag/runs/{runId}/decisions/{decisionId}/answer` | `{"option":"approve","note":"...","answeredBy":"..."}` | Full `DagRunState` (idempotent: answering an already-answered decision returns current state 200, not error) | 404 / 400 |
| POST | `/api/sdag/runs/{runId}/nodes/{nodeId}/retry` | `{"instruction":"..."}` | Full `DagRunState` | 404 / 409 |
| GET | `/api/sdag/runs/{runId}/events?limit=&beforeId=` | — | `{"events":[EventLogRecord...]}` | — |
| GET | `/api/sdag/runs/{runId}/attempts?nodeId=&limit=` | — | `{"attempts":[AttemptRecord...]}` | — |
| GET | `/api/sdag/runs/{runId}/decisions` | — | `{"decisions":[DecisionRecord...]}` | — |
| GET | `/api/sdag/runs/{runId}/stream` | SSE: emits `event: snapshot\ndata: <DagRunState JSON>\n\n` whenever `GetRun` version changes (server polls GetRun every 1s internally); `retry: 2000` first line; `: ping` comment every 15s | text/event-stream | — |
| POST | `/api/sdag/tools/{toolName}` | `{"_auth":{"runId":"...","runToken":"..."}, ...toolArgs}` | Tool result JSON directly (top-level tool fields) or `{"ok":false,...}` on error with proper HTTP status | 403 `run_token_invalid` |

### `/sdag-tools/{toolName}` (loopback only, no global Bearer required; ONLY for coordinator `dag_*` tools)
- MUST check client IP from `r.RemoteAddr` (`net.SplitHostPort`) is loopback → else 403 `{"code":"forbidden","message":"loopback only"}`.
- Body: `{"_auth":{"runId":"...","runToken":"..."}, ...}` → pass the FULL args map (including `_auth`) to `svc.InvokeTool(ctx, toolName, args)`.
- On success: write returned value as JSON with HTTP 200.
- On error: if `*SDagError` use its Status & `{ "error": e.Message, "code": e.Code }`; otherwise HTTP 400/500 with `{"error": err.Error(), "code":"internal_error"}`.

### `/api/sdag/mcp` (`NewMCPHandler(svc)`)
- Standard JSON-RPC 2.0 HTTP (non-SSE POST). Supports:
  - `initialize` → `{"jsonrpc":"2.0","id":...,"result":{"protocolVersion":"2024-11-05","capabilities":{"tools":{}},"serverInfo":{"name":"sdag","version":"1.0.0"}}}`
  - `notifications/*` → HTTP 202 empty body
  - `tools/list` → the 7 `dag_*` tools with name, description, inputSchema (JSON Schema object)
  - `tools/call` → params `{name, arguments}`; calls `svc.InvokeTool(ctx, name, arguments)`; returns MCP `{"content":[{"type":"text","text":<json-string>}]}` (and `isError:true` on error). Tool `arguments._auth` carries runId/runToken.

## 2. Coordinator `dag_*` tool args (used by `InvokeTool` and Step `EventToolAction`)

- `_auth`: `{"runId":"...","runToken":"..."}` REQUIRED for all 7 tools. `InvokeTool` verifies `SHA256Hex(runToken) == state.Coordinator.RunTokenHash` AND `_auth.runId == runId` else `SDagError{403, "run_token_invalid", ...}`.
- `clientCallId` (string, optional but recommended) cached in `state.ToolResults[clientCallId]` for idempotent replay of mutating tools.
- `dag_read_state`: `{}` or `{includeOutputs?:bool}` — handled directly in `Manager.InvokeTool` (read-only, no actor CAS needed). Returns map with `runId,status,specVersion,coordinator` (omit `runTokenHash` or keep — do not leak `runTokenHash` unnecessarily; omit `runTokenHash` from tool results!), `nodes` (array or map of node summaries incl. `status,iteration,attempt,model,executionTrack,sessionId,workerId,verdict,lastError,outputs` when includeOutputs), `openDecisions` (only `status=="open"` plus recent answered summary), `budgetUsed`, `feedbackIters`, `lastCheckpoint`,`expectedNext`.
- `dag_inspect`: `{nodeId:string, lines?:int}` — handled directly in `Manager.InvokeTool` (read-only): `driver.RecentTranscript(ctx, target, limit)` (limit default 8, max 30, cap output to 32KB) + node `LastError`, `GateResults`, `Verdict`. Never includes coordinator `runToken`.
- Mutating tools → delivered via `actor.call(Event{Type: EventToolAction, Tool: &ToolCall{...}})` so `Step` serializes and CAS-persists:
  - `dag_dispatch`: `{nodeIds:[...], extraInstructions?:{"<nodeId>":"..."}, clientCallId}`. Rejects if any arg map has `"model"` key or `args.model != nil` (error `model_locked`). Only `ready` nodes (or failed nodes only via `retry` path — prefer strict `ready` only; if not ready return per-node `{nodeId, accepted:false, reason}` without failing whole batch unless all rejected — return `{results:[{nodeId,accepted,turnKey?,reason?}]}`. Freeze reply shape: `{"results":[{"nodeId":"...","accepted":true,"turnKey":"..."}]}`). Side effect: nodes move `ready→dispatching` in same CAS and emit `EffectDispatchNode`.
  - `dag_propose_patch`: `{patch:[{"op":"replace","path":"/nodes/0/prompt","value":"..."}], reason, clientCallId}`. Support JSON-Patch-like ops (`replace`/`add` on `/nodes/<idx>/prompt`, `/nodes/<idx>/retry`, `/coordinator/charter` etc. — and also allow `{op:"replace", path:"/nodes/<nodeId>/prompt", value:"..."}` where second segment is nodeID — normalize by node ID or index). Sensitive paths containing `/model`, `maxIterations`, `/budget`, or deleting approval nodes → do NOT apply; instead create an OpenDecision (`reason:"coordinator"`, question describing requested change, options approve/reject) and return `{"applied":false,"requiresApproval":true,"decisionId":"..."}`. Safe prompt/retry patch applies directly: update `state.Spec` (and node model snapshot untouched), bump `SpecVersion+1`, append audit event, return `{"applied":true,"requiresApproval":false,"specVersion":N}`.
  - `dag_run_gate`: `{nodeId, gateId?, clientCallId}` — ONLY runs commands already declared in `state.Spec` for that node (`node.acceptance.gates` matching `gateId` if given else all, or `node.gate` for kind=gate). Step emits `EffectRunGates` (bumps `node.GateRunSeq`) and returns `{"accepted":true,"gateRunSeq":N}` immediately (async result arrives via `EventGateFinished`).
  - `dag_request_decision`: `{nodeId?, question, options:[{value,label,description?}], blocking?, clientCallId}` — adds `OpenDecision{Status:"open", Reason:"coordinator"}`; if `blocking==true` and `nodeId` set, node → `waiting_human`. Returns `{"decisionId":"...","status":"open"}`.
  - `dag_checkpoint`: `{summary, expectedNext, nodeNotes?}` — sets `Coordinator.LastCheckpoint`, `Coordinator.ExpectedNext`, returns `{"ok":true}`. Does NOT wake coordinator for this tool's own call (avoid self-wake loops from coordinator's own turn actions!). IMPORTANT: while coordinator itself is executing tools inside its active turn (`Coordinator.ActiveTurnKey != ""`), tool actions MUST NOT generate a new `PendingOutbox` wake for the coordinator itself — instead mark inbox dirty if other things happened so next wake happens AFTER current turn settles.

## 3. Pure Step semantics rules (for WP-2)

### Startup & graph
- `EventStarted` (initial status `pending`): transitions to `running` (set `StartedAt`, `BudgetUsed.StartedAtMs`), evaluates initial readiness of root nodes (nodes with no forward `edges` pointing into them): `pending → ready`.
- Root/ready progression after each state change:
  - `kind == "approval"` node when `ready` → IMMEDIATELY `waiting_human` + append OpenDecision (`reason:"approval_node"`, options `[{value:"approve",label:"批准"},{value:"reject",label:"拒绝"},{value:"abort",label:"终止运行"}]`, id `"dec-"+runID+"-"+nodeID+"-"+iteration` — deterministic!). Never dispatched to LLM via `EffectDispatchNode`.
  - `kind == "gate"` node when `ready` AND (`autoDispatch==true` OR dispatched by `dag_dispatch` or by auto-gate rule): choose deterministic harness rule: **gate nodes auto-run immediately when `ready`** (emit `EffectRunGates` with single gate `{id:"command", command: node.gate.command, cwd: node.gate.cwd, timeoutMs: node.gate.timeoutMs, MustPass: ptr(true)}`, `node.Status = verifying`, bump `GateRunSeq`). `dag_dispatch` on a `ready` gate node is also accepted and does the same.
  - `work`/`review` nodes with `autoDispatch == true`: `ready` → emit `EffectDispatchNode` (same logic as `dag_dispatch` acceptance) automatically.
  - `work`/`review` with `autoDispatch == false` (default): stay `ready` until coordinator `dag_dispatch` (or user `retry`).

### Prompt rendering (`render.go`)
- Placeholder syntax `{{ ... }}` simple dotted paths resolved against map:
  - `params.<k>` from `state.Params`
  - `inputs.<key>` from merged `edge.inputMapping` of incoming satisfied edges: for each `edge` with `from=U, to=N`, each mapping `k: expr` where `expr` like `"nodes.dev.outputs.summary"` or `"nodes.dev.outputs"` or `"nodes.dev.gateLogs.build.tail"` → evaluate dotted ref against `state.Nodes[U]` (`outputs`→`Outputs`, `verdict`→`Verdict`, `gateResults`/`gateLogs.<id>.tail`→gate result tail). Also expose `inputs.<fromID>.<field>` (`verdict`, `outputs`, `lastOutput`) for every direct upstream node automatically.
  - `feedback.block` → `node.FeedbackContext` (if empty → `""`), `feedback.iteration`, `feedback.findings`.
  - `outputs.<key>` / `verdict` → current node's own prior outputs when relevant.
  - Unknown variables → `""` (never fail render). Truncate any single injected upstream value over 24KB with note + artifact path hint.
- `RenderNodePrompt` appends an upstream JSON digest section when `InputContext` non-empty so downstream LLM reliably sees structured handoffs even without exact template var names.

### Verdict extraction & acceptance
- On `EventTurnSettled` for node session matching active turn (match `ev.TurnKey == node.ActiveTurnKey` OR (`ev.TurnID != "" && ev.TurnID == node.ActiveTurnID`) OR (`node.Status in (running, dispatching)` and turnKey prefix matches `sdag-node-<runID>-<nodeID>-`)): extract final text via `RecentTranscript` — NOTE: pure Step CANNOT do IO, so `EventTurnSettled` should carry `OutputText`? Let's freeze: actor (WP-4) fetches `driver.RecentTranscript(ctx, target, 5)` on turn settlement BEFORE enqueueing `EventTurnSettled` and puts extracted tail into `Event.Note`? NO — add explicit field `OutputText string` on `Event`? Use `Event.Note` ONLY for note is confusing. Let's use `Event.Note` for human note and add `OutputText` — we will add `OutputText string` to `Event` in `contracts.go` right now so WP-4 populates it and Step stays pure with zero IO.
- Verdict parse from output text: find last JSON object containing `"verdict"` key (`PASS`/`FAIL` case-insensitive, also ````json` fenced block), set `node.Verdict`.
- Run acceptance gates (`node.acceptance.gates`) via `EffectRunGates` (`Status=verifying`, bump `GateRunSeq`, append audit). If no gates configured, evaluate verdict acceptance immediately in Step (still inside `EventTurnSettled` handling).
- Acceptance pass rules:
  - `mustPass` gates (all gates where `Required()` is true, default true) all `passed`.
  - `successWhen` explicit: `gates_only` ignores verdict; `verdict_only` ignores gates; default `all_gates_pass_and_verdict_pass` BUT if `requireVerdict` is false, verdict is NOT required to be PASS — only `requireVerdict:true` (or `successWhen` containing `verdict_pass` when `requireVerdict:true`) requires verdict. Careful freeze: requireVerdict controls verdict requirement: if `acceptance.requireVerdict == true`, require parsed `node.Verdict` (and for forward-progress `verdictOnlyPass` check `node.Verdict=="PASS"` only for direct edge condition; feedback routing handles FAIL). Specifically:
    - Node is execution-success (`succeeded`) iff: required gates passed AND (`requireVerdict` false OR `node.Verdict` is `"PASS"` or `"FAIL"` — i.e., verdict present and valid!). (`verdict='FAIL'` on a review node means review completed its job and produced FAIL → `succeeded`, then feedbackEdges route it.) If `requireVerdict` true and verdict missing/invalid → execution failure path (retry/onFailure). This matches report 7.5.2 row 6.
- After node → `succeeded`:
  1. Evaluate feedback edges `fe` where `fe.from == node.ID`: test `fe.when` (default if empty: `verdict == 'FAIL'` when node.Verdict != "") with expression evaluator over `{outputs: node.Outputs (plus verdict key), verdict: node.Verdict, nodes: <all node outputs/verdicts>, params: state.Params}`.
     - If matched and `FeedbackIters[fe.ID] < fe.MaxIterations`:
       `S = ForwardClosure(state.Spec.Edges, fe.to)` (includes `fe.to` and all transitive targets along forward `edges`, EXCLUDING nothing — includes `fe.from` if reachable, e.g. review). Reset all `n in S` with `Status` not running? Reset ALL nodes in `S` (their old turns already settled or superseded; increment `Iteration+1`, `Attempt=0`, `Status=pending`, clear `ActiveTurnKey, ActiveTurnID, Verdict, NextRetryAt, LastError`, keep `SessionID, ExecutionTrack, Model, WorkerID`), `FeedbackIters[fe.ID]++`, write `FeedbackContext` on `nodes[fe.to]` containing reviewer verdict/findings summary + outputs JSON snippet, then recompute readiness for `S` (roots of S / whose forward predecessors outside S are all satisfied → `ready`).
     - If matched and `FeedbackIters[fe.ID] >= fe.MaxIterations`: apply `fe.onExhausted`: `"fail"` → mark `nodes[fe.to]` and run `Status=failed` (`ResultSummary` reason `feedback_exhausted`); `"ask_human"` → create OpenDecision (`reason:"feedback_exhausted"`, options `[{value:"extend_once",label:"再给一次机会（上限+1）"},{value:"abort",label:"终止运行"}]`), `nodes[fe.to].Status = waiting_human`, run stays `running` (not failed) while waiting human.
  2. Recompute forward readiness for downstream nodes (see join policy below).
  3. Check run completion: if all nodes have `Status` in `{succeeded, skipped}` (and at least one node exists) AND `len(open decisions)==0` → `run.Status = succeeded` (`FinishedAt` set, `ResultSummary` summary string). `approval` approved counts as `succeeded`.

### Forward dependency, `joinPolicy` and `condition`, `skipped` propagation
- Edge `e=(U,N)` satisfied iff `U.Status == succeeded` AND (`e.condition == ""` OR expr true over `{outputs: U.Outputs, verdict: U.Verdict, nodes: ..., params}`).
- Evaluate dead-path (`skipped`) when for EVERY forward in-edge `e=(U,N)` one of these holds: `U.Status in (failed, cancelled, skipped)` (and cannot recover) OR (`U.Status` is terminal `succeeded`/`skipped` AND condition evaluated false) OR (`U` is an ancestor whose own path is provably unsatisfiable). Simplify safely: only mark `N` `skipped` when ALL incoming edges have upstream `U` in `{succeeded, skipped, failed, cancelled}` (i.e. no upstream still `pending/ready/dispatching/running/verifying/waiting_human`) and (for `joinPolicy all` at least one edge unsatisfied; for `joinPolicy any` zero edges satisfied). Propagate transitively.
- Readiness (`N` currently `pending`):
  - If `N` has zero forward incoming edges → `ready`.
  - `joinPolicy.type` default `"all"`: if all incoming edges have upstream `succeeded` AND every edge condition is true → `ready`. (If some edge conditions are false on succeeded upstreams, handle via dead-path rule above once all upstreams terminal.)
  - `joinPolicy.type == "any"`: as soon as ≥1 incoming edge satisfied → `ready`; only `skipped` when all upstreams terminal and 0 edges satisfied.

### Failure, retry, `onFailure`, timeouts
- Execution failure (turn failed/aborted, verdict required missing, mustPass gate failed, timeout):
  - `node.Attempt` starts at 1 on first dispatch; `maxAttempts` default `1` (`retry.maxAttempts` if set, 1..10).
  - If `node.Attempt < maxAttempts`: schedule retry — `node.Status = pending`? Keep `node.Status = pending` and set `NextRetryAt = now + backoffMs` (backoff default 5000ms) + emit `EffectScheduleTimer` (`TimerKind:"retry"`, `TimerKey: nodeID`, `DelayMs: backoffMs`); on retry timer (or immediate if backoffMs==0 handled by timer anyway) if `node.Attempt < maxAttempts` increment happens at dispatch (`dag_dispatch`/autoDispatch increments `Attempt` from its prior value and clears `NextRetryAt`; initial `ready` has `Attempt=0` so first dispatch sets `Attempt=1`). Freeze this counter convention: `Attempt` counts dispatched attempts (`0` before first dispatch, incremented by 1 on each dispatch to `1, 2, ...`). Retry timer makes node `ready` again (and if `autoDispatch` true emits dispatch effect immediately; if `autoDispatch` false leaves `ready` AND wakes coordinator so coordinator can `dag_dispatch` or inspect — plus allow `dag_dispatch` to auto-dispatch retry-ready nodes).
  - If retries exhausted or `node.Attempt` already at max: apply `onFailure` (default `"ask_coordinator"`):
    - `fail_fast` → `node.Status = failed`, `run.Status = failed` (cancel other running? mark run failed; optionally emit `EffectInterruptNode` for active running nodes).
    - `ask_coordinator` → `node.Status = failed` (or keep `failed`), append inbox event and wake coordinator so coordinator can `dag_inspect` + decide retry/escalate/patch (coordinator `dag_dispatch` on a `failed` node whose `onFailure` was `ask_coordinator` is allowed: it resets `Attempt`? Allow `dag_dispatch` on `failed` node ONLY when an open decision or coordinator explicitly calls retry via `dag_dispatch` — simplest: `dag_dispatch` accepts `ready` OR `failed` nodes with `onFailure != "fail_fast"`; dispatching a `failed` node increments `Attempt` and sets `running/dispatching`).
    - `ask_human` → create OpenDecision (`reason:"on_failure"`, options `[{value:"retry",label:"重试（补充指令）"},{value:"skip",label:"跳过该节点"},{value:"abort",label:"终止运行"}]`), `node.Status = waiting_human`.

### Decision answer (`EventDecisionAnswer`)
- Idempotent: if decision already `answered`, return unchanged Next (`Effects` nil, no duplicate state transition).
- Find decision by ID (must belong to run) and mark `Status="answered"`, `SelectedOption=option`, `AnswerNote=note`, `AnsweredBy=answeredBy`, `AnsweredAt=now`.
- Route by `decision.Reason`:
  - `approval_node` (`decision.NodeID` set): if `option == "approve"` → node `succeeded` (and continue downstream readiness, feedback & run-completion checks); else if `option == "abort"` → `node.Status = cancelled` and `run.Status = cancelled` (`FinishedAt`); else (`reject` etc.) → `node.Status = failed`, `run.Status = failed` (`ResultSummary` includes reason/note) — unless coordinator later retries manually via `retry` HTTP.
  - `feedback_exhausted`: `option == "extend_once"` → `fe` maxIterations NOT mutated permanently? Record an allowance: simplest mutate `Spec.FeedbackEdges[k].MaxIterations += 1` AND `SpecVersion+1` (user explicitly approved one extra iteration — persisted in state so crash-safe!), set `nodes[nodeID]` (and affected closure? just re-trigger feedback logic or set `nodes[fe.To].FeedbackContext` and reset target closure like feedback trigger, incrementing FeedbackIters) — cleanest: increment `MaxIterations` by 1 in Spec and directly run the same feedback-reset routine for that `fe`. `option == "abort"` → run `cancelled`. Otherwise treat as abort/fail (`failed`).
  - `on_failure` / `coordinator` (with `NodeID`): `option in ("retry","continue","approve")` or any option not in `("abort","skip","reject")` → set node `FeedbackContext` += answer text, if `option=="skip"` → node `skipped` (and evaluate downstream), else if `option in ("abort","reject")` → node `failed` (or run cancelled for `abort`), else → node `pending`, clear `NextRetryAt`, recompute readiness → `ready` (and autoDispatch if set). For coordinator-only decisions without node action → just record answer and append inbox item.
  - After applying answer: append `InboxItem` describing decision answer, evaluate graph progression/completion, and schedule coordinator wake (urgent — skip debounce).

### Coordinator wake & coalescing (`PendingOutbox`, `Inbox`, `InboxSeq`, `LastWokenInboxSeq`)
- Append an `InboxItem` (and increment `InboxSeq`, cap `Inbox` slice to last 200 items) on noteworthy events: node `succeeded`/`failed`/`waiting_human`, feedback triggered/exhausted, decision answered, goal paused/failed/met, gate result failure, run restored anomalies. Do NOT append inbox items for coordinator's own checkpoint tool or coordinator wake delivery ack.
- When `run.Status == running` (NOT when paused/terminal), `Coordinator.PendingOutbox == nil`, and `InboxSeq > LastWokenInboxSeq`:
  - If `Coordinator.ActiveTurnKey != ""` (coordinator busy): do NOT create outbox now; coalescing happens when `EventTurnSettled` for coordinator clears `ActiveTurnKey` (at end of handling that event, same wake check runs).
  - If coordinator idle and `Budget.MaxCoordinatorWakes > 0 && BudgetUsed.CoordinatorWakes >= Budget.MaxCoordinatorWakes`: budget exceeded → set `run.Status = paused` and create OpenDecision (`reason:"budget_exceeded"`, options `[{value:"continue",label:"放宽上限并继续（+50次唤醒）"},{value:"abort",label:"终止"}]` — on `continue` option in Step: `Spec.Budget.MaxCoordinatorWakes += 50`, `run.Status = running`). Otherwise:
    - `WakeSeq++`, `BudgetUsed.CoordinatorWakes++`, `LastWokenInboxSeq = InboxSeq`.
    - Build `WakeOutboxItem{WakeKey: "wake:<runID>:<WakeSeq>", TurnKey: "sdag-wake-<runID>-<WakeSeq>", MessageText: RenderWake(...), CreatedAt: now}` — `Step` is pure: render via `state`'s inbox & snapshot — `Step` itself cannot call injected `RenderWakeFn`; instead `Manager` calls `Step` and if `Next.Coordinator.PendingOutbox != nil && Next.Coordinator.PendingOutbox.MessageText == ""`, `Manager` fills `MessageText = deps.RenderWakeFn(Next, deps.ToolsBaseURL)` before CAS (or Step builds a minimal plain text summary itself — let `Manager` fill empty `MessageText` using `RenderWakeFn` before CAS!). Document: Step sets `PendingOutbox.MessageText = ""` (or brief placeholder) and actor populates it with `RenderWakeFn` immediately before CAS.
    - Emit `Effect{Type: EffectDeliverCoordinatorWake, Wake: outboxCopy}`.
- Also trigger initial wake on `EventStarted` even if inbox empty (initialize coordinator): create an initial `InboxItem{Type:"run.started", Summary:"run initialized, please review DAG and dispatch ready root nodes"}` before wake check so coordinator gets the initial wake with full DAG overview.

### Event dedup & history
- Step checks `state.RecentEventIDs[ev.ID]`: if `ev.ID != ""` and already present and `ev.Type != EventToolAction` (tools use `clientCallId` dedup via `ToolResults`) → return `StepResult{Next: state, Effects: nil}` without mutation (Note: returning original pointer `state` with zero changes tells actor to skip CAS — freeze: if `StepResult.Err == nil` and actor sees `Next == state` (same pointer) or no version-affecting change, actor skips CAS. Safer: add explicit field `SkipPersist bool` to `StepResult`? Let's add `Skip bool` to `StepResult` in contracts.go!). If new, record `RecentEventIDs[ev.ID] = now` and prune entries older than 24h (cap ~5000).

### Run control
- `EventPause`: if not terminal → `Status = paused` (do not emit new wakes or auto-dispatches; existing running turns continue).
- `EventResume`: if `paused` → `Status = running`, evaluate readiness/auto-dispatch + coordinator wake if `InboxSeq > LastWokenInboxSeq` or still active.
- `EventCancel`: if not terminal → `Status = cancelled`, `FinishedAt`, all non-terminal nodes → `cancelled`, open decisions → `cancelled`, `PendingOutbox = nil`, emit `EffectInterruptNode` for nodes with `ActiveTurnKey != ""` / `ActiveTurnID != ""`.

## 4. Placeholder & field addendum (contract Go structs)

`Event.OutputText string` — last assistant text fetched by actor (`RecentTranscript`) on turn settlement (truncated to 64KB). Step uses `ev.OutputText` (no IO in Step!).
`StepResult.Skip bool` — true when event was deduplicated/no-op so actor skips Store CAS and audit.

`Kind="approval"` decision options convention: `"approve"`, `"reject"`, `"abort"`.
`feedback_exhausted` options: `"extend_once"`, `"abort"`.
`on_failure` options: `"retry"`, `"skip"`, `"abort"`.
`budget_exceeded` options: `"continue"` (relaxes `maxCoordinatorWakes` by +50 and resumes run, or raises other budget field appropriately), `"abort"`.
