# GAPS — pkg/computeruse (Path B)

Known limits and follow-ups, in priority order. Nothing here blocks the package
from compiling or its own tests from passing.

1. **Only admin/base registration.** Per ownership, the only edit outside
   `pkg/computeruse` was `pkg/tool/builtin/register.go`. `RegisterAll` runs in
   `RegisterBaseToolsWithStore`, so `ToolProfileAdmin`, `RegisterBaseTools` (CLI
   main path, `cmd/claude-go/main.go`) and subagents built without a profile get
   the six tools. Narrow profiles in `pkg/tool/builtin/profile.go` (chat,
   research, team, analysis, coding) do not — they would need
   `computeruse.RegisterAll(reg)` added there by the owner of that file.
   `ToolNameCatalog` stays consistent automatically because it runs real
   registration (catalog tests pass).

2. **`pkg/agent` capability registry is now stale.** Removing `ComputerUseStatus`
   and registering six new names makes
   `pkg/agent/constraints_registry_test.go:TestProfileCaps_每个工具都已分类`
   report `computer_observe`, `computer_action`, `computer_find`,
   `computer_delegate`, `computer_task_status`, `computer_stop` as
   unclassified. That file is outside this component's ownership and was already
   failing on other new tools (`webapp_session_create`, `bot_classify_sessions`).
   Suggested classification: all six → `agent.CapAdminExtra` (matching the
   existing `ComputerUse*` comment in `constraints.go`); drop or replace the
   stale `ComputerUseStatus` entry. `TestProfileCaps_与真实注册表双向一致`
   still passes because unclassified names count as 0 (only admin has them).

3. **No session-level `enableComputer` gate in claude-go.** Tools are always
   registered in the base/admin registry; there is no claude-go config flag that
   hides them when computer use is disabled. The plan acceptance criterion
   "`enableComputer` 关闭时工具不出现" requires host-level filtering (engine
   `AllowedTools`/`DisallowedTools` or a session config check before exposing
   tools) or runtime token absence. Runtime session validation/token role
   remains the hard authorization gate.

4. **No live cu-runtime integration test.** Per task rules no runtime was
   started/deployed and no live service was touched. All tests use `httptest`
   fakes; contract shapes were implemented from `contracts/CONTRACT.md`. A
   smoke run against a real runtime (observe -> R0/R1 action -> R2 pending
   approval -> stop -> delegate/task_status) is still required by the main
   integration owner.

5. **Approval UX and global permission layer live outside this package.**
   R2/R3 `computer_action` calls return `pending_approval` data (`approval_id`,
   `action_id`, `risk`, `requires_force`) and `CheckPermissions` returns `nil`.
   This assumes the webapp approval card / runtime gate intercepts pending
   approvals. Note the engine's `pkg/permissions.Checker` (`GlobalPerm`) still
   runs after `CheckPermissions`: in `default`/`auto`/`dontAsk` modes it raises
   Ask (or Deny in `dontAsk`) for any non-read-only tool. Because `action`,
   `delegate` and `stop` are non-read-only, hosts that want the runtime R0–R3
   gate to be the only approval step must add allow rules / session allowed
   tools for them (or use bypass mode); otherwise non-interactive sessions get
   `权限待确认`, and even emergency `computer_stop` can be caught by the ask.
   `observe`, `find` and `task_status` are read-only and pass `default`/`auto`
   modes directly. Plan mode denies non-read-only tools (expected).

6. **Legacy tools removed without aliases.** `ScreenCapture`, `MouseAction`,
   `KeyboardAction`, `ComputerUseStatus` (and old files
   `capture/keyboard/mouse/platform/security.go`) are gone; no exported
   compatibility symbols remain because no callers existed in the repo. Any
   out-of-tree caller must migrate to the new `computer_*` names. The old
   `RegisterAll(reg, nil)` signature is now variadic `RegisterAll(reg, opts...)`.

7. **Token/config coverage.** Only the agent token file
   `~/.config/cu-runtime/agent.token` (or `Options.TokenFile`) is supported; an
   admin token can only come from `CU_RUNTIME_TOKEN`/`Options.Token`, and no
   admin operations (approvals/resume/delete) are exposed (six tools only). File
   permissions are not enforced/checked; token file errors do not echo file
   contents. Env is read per call. There is no `CU_RUNTIME_TIMEOUT` env (use
   `Options.Timeout`); default is 60s, and no retries are attempted.

8. **Caps / schema deviations.**
   - Content cap is 8000 bytes (`< 8KB` target). An oversized response loses its
     structured fields (only a UTF-8-safe preview envelope is returned); the
     image attachments are kept. `truncated_content` is not an error.
   - Images: max 4 per result, 4 MiB raw each; HTTP response buffered up to
     16 MiB. Larger responses/images return `runtime_bad_response` /
     `image_too_large` / `runtime_response_too_large`.
   - `computer_action` schema adds `ms` and `reason` (runtime wait/no_input
     params) beyond the bridge's parameter list; every tool adds optional
     `session_id` as allowed by Path B. `computer_delegate` schema exposes only
     `instruction/planner/script` (no `task_id`/`max_steps`), though any extra
     JSON fields supplied by the model are passed through unchanged.
   - `computer_action` does not locally validate coordinate/action enum values;
     cu-runtime returns the canonical error (e.g. `bad_action`).

9. **Response-shape assumptions.** Primary path is the unified `/tool` result.
   The legacy raw fallback only extracts `jpeg_b64` from root or
   `observation`/`result`/`frame`, and treats a top-level `error`/`is_error`
   as errors. If a future runtime changes those node shapes, images would be
   dropped rather than leaked (fail-closed for Content), but should be updated.

10. **No `Content` image guard beyond patterns.** Actual returned image bytes,
    data URIs, and ≥512-char base64 runs are scrubbed. An unrelated short
    (<512 char) base64-looking string in runtime prose is left untouched to
    avoid mangling legitimate text; no real screenshot can be that small.

11. **Governance tool-name inventory is stale.** `pkg/evolution/govern/authority.go`
    has `"computeruse": true` in `mutatingTools` and does not list any
    `computer_*` name in `knownTools` (outside ownership). If governance ever
    validates artifacts that declare the new tools, it will treat them as
    unknown/fail-closed until `computer_observe/find/task_status` (read-only) and
    `computer_action/delegate/stop` (mutating) are added to that inventory.
    No current claude-go test exercises this.

12. **Prompt-injection labeling.** Tool descriptions instruct the model to
    treat screen text/accessibility labels/task results as untrusted data, but
    `ToolResult.Trust` is left unset ("" = local unmarked, like `FileRead`), so
    EDG/harness trust consumers do not see `"untrusted"` for these results.
    Marking them untrusted would be a policy decision for the harness owner.

13. **Git status.** In the worktree the five legacy source files are deleted,
    `tools.go` is replaced by the new implementation, and `client.go`,
    `README.md`, `GAPS.md`, and the two test files are untracked; the staged
    index was restored to clean (no commit/push). Another session's dirty files
    (`pkg/botapi/router.go`, `pkg/botruntime/{side_db,spec,turn}.go`, bot files)
    were not touched.
