# pkg/computeruse — claude-go native computer-use tools (Path B)

Thin Go client for the cu-runtime HTTP API (cu-stack contract v1). The former
in-process `ScreenCapture` / `MouseAction` / `KeyboardAction` /
`ComputerUseStatus` tools (which shelled out to `grim`/`scrot`/`xdotool` and put
base64 screenshots inside `ToolResult.Content`) were removed. They cannot be
registered or leak image data.

## Tools

`RegisterAll(reg)` registers exactly six tools through `tool.Registry`; the
`builtin` package calls it from `RegisterBaseToolsWithStore`
(`pkg/tool/builtin/register.go`). Registration performs no I/O and reads no
token files.

| Tool | Runtime `tool` | Arguments (contract names + `session_id`) | Read-only / concurrent |
|---|---|---|---|
| `computer_observe` | `observe` | `include_elements?` | yes / yes |
| `computer_action` | `action` | `action` (required), `x`, `y`, `element_id`, `text`, `key`, `keys`, `button`, `count`, `dx`, `dy`, `from_x`, `from_y`, `to_x`, `to_y`, `duration_ms`, `intent`, `target_label`, `action_id`, plus `ms`, `reason` for wait/no_input | no / no |
| `computer_find` | `find` | `query` (required), `role?` | yes / yes |
| `computer_delegate` | `delegate` | `instruction` (required), `planner?` (`auto`/`script`/`model`), `script?` | no / no |
| `computer_task_status` | `task_status` | `task_id` (required), `wait_ms?` | yes / yes |
| `computer_stop` | `stop` | `reason?` | no / no |

Every tool accepts an optional `session_id`, which is stripped before the
`arguments` object is sent and used as a transport-level session override.

## HTTP contract

```
POST {CU_RUNTIME_URL}/v1/sessions/{session_id}/tool
Authorization: Bearer <agent token>
Content-Type: application/json

{"tool":"observe|action|find|delegate|task_status|stop","arguments":{...},"source":"claude-go"}
```

The runtime must answer with the unified result:

```json
{"content":[{"type":"text","text":"..."}],
 "images":[{"media_type":"image/jpeg","data":"<b64>","width":1280,"height":720}],
 "structured":{}, "is_error":false}
```

### Configuration (resolved per call; env is read at call time)

| Setting | Precedence |
|---|---|
| Runtime URL | `Options.RuntimeURL` → `CU_RUNTIME_URL` → `http://127.0.0.1:18490` |
| Token | `Options.Token` → `CU_RUNTIME_AGENT_TOKEN` → `CU_RUNTIME_TOKEN` → `Options.TokenFile` → `~/.config/cu-runtime/agent.token` |
| Session id | per-call `session_id` arg → `Options.SessionID` → `CU_SESSION_ID` |
| Source | `Options.Source` → `claude-go` |
| Timeout | `Options.Timeout` (0 = 60s; negative = context only) |

Session ids must match `^[A-Za-z0-9_-]{1,64}$`. Runtime URLs must be absolute
`http(s)` with a host; embedded credentials, query strings and fragments are
rejected without echoing them. An accidental `Bearer ` prefix in a token env or
file value is stripped. The internal transport bypasses proxies for
loopback names (`localhost`, `127.0.0.1`, `::1`, `*.localhost`) and refuses
redirects so the bearer token cannot be forwarded.

## Result mapping

- **Images** → `ToolResult.Images` as
  `[]types.MediaSource{{Type:"base64", MediaType:<media_type>, Data:<canonical b64>}}`.
  Data URIs, wrapped base64 whitespace, missing media types (default
  `image/jpeg`) and `image/jpg` are normalized; duplicates are removed
  (up to 4 images, 4 MiB raw bytes each). Invalid/oversized images become error
  results, never partial images.
- **Content** → compact JSON (no newlines, never image base64). Object text is
  compacted; `structured` keys are merged into JSON text (or appended to a
  human summary as `message` + structured keys); base64 runs, data URIs, the
  configured token and `Bearer <credential>` echoes are scrubbed.
  `Content` is capped at 8000 bytes; larger payloads become a valid
  `{"truncated":true,"reason":"content_cap","preview":"..."}` envelope cut on a
  UTF-8 boundary.
- **IsError** ← `is_error`. Failures are `IsError:true` with compact JSON
  `{"error":{"code","message","http_status"?,"details"?}}`. Oversized details
  are dropped with `details_truncated:true`; oversized messages are shortened,
  but the error code/envelope is always preserved. Errors never include the
  bearer token or image data (base64/details are redacted).
- **HTTP status mapping**: 400 → `bad_request` / body code, 401 →
  `unauthorized` (with `CU_RUNTIME_AGENT_TOKEN` hint), 403 → body code /
  `forbidden`, 404 → `not_found`, 409 → body code / `conflict`, 423 →
  `session_paused`, 429 → `rate_limited`, 501 → `unsupported`, 502/503/504 →
  `runtime_unavailable`, 3xx → `runtime_redirect`, other 5xx →
  `runtime_internal`; body-supplied `error.code`/`error.message`/`error.details`
  are preserved when present.
- A defensive fallback handles non-unified legacy bodies containing
  `jpeg_b64` at the root or under `observation`/`result`/`frame`: the image is
  moved to `Images` and scrubbed from `Content`.
- `computer_action` R2/R3 pending approvals are **not** errors: the runtime's
  `structured` fields (`status:"pending_approval"`, `action_id`, `approval_id`,
  `risk`, `requires_force`) and explanatory text are returned to the model as
  data, with no image. `CheckPermissions` returns `nil`: the cu-runtime R0–R3
  gate and webapp approval card are the approval authority, so the tools add no
  prompt of their own. However, the engine's global permission checker still
  applies on top: in `default`/`auto`/`dontAsk` modes it will Ask/Deny any
  non-read-only tool (`computer_action`, `computer_delegate`, `computer_stop`)
  unless the host allow-lists them or runs in bypass mode. `observe`, `find`
  and `task_status` are read-only and pass those modes without an allow rule.
  See `GAPS.md`.

## Files

- `client.go` — configuration resolution, HTTP call, response/error/image/
  content/scrub/cap logic.
- `tools.go` — tool names, JSON schemas, `runtimeTool`, constructors and
  `RegisterAll`.
- `tools_test.go`, `response_test.go` — `httptest` fake-runtime tests (bearer,
  paths, schemas, config precedence, all six tools, images, content/scrub/cap,
  error mapping, redirects, timeouts, legacy fallback).
- `GAPS.md` — known integration limits and follow-ups.

## Tests

```bash
go test ./pkg/computeruse/...
go test -race ./pkg/computeruse/...
go build ./pkg/tool/...
```

No live runtime, Docker or network is required.
