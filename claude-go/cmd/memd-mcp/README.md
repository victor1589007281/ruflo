# memd-mcp

Claude Code 侧的 MCP stdio 适配器，把共享记忆库（memd）的
`memory_search` / `memory_read` / `memory_feedback` / `memory_write` / `entity_resolve` /
`memory_promote` / `memory_evaluate` / `memory_forget` 暴露给模型。

- 传输：stdio，逐行 JSON-RPC 2.0（一帧一行，不需要 Content-Length）。
- stdout 只写协议 JSON；日志全部走 stderr。
- 协议版本：`2024-11-05`。
- memd 地址由 `MEMD_URL` 指定（默认 `http://127.0.0.1:8080`，即 `agentdb serve --memd` 的地址）。
- 搜索/读取/实体超时 2s，写入 5s，晋升/复现 30s（服务端可能同步 embedding 与复现校验）；
  memd 不可达时工具返回 `isError: true`，不会阻塞会话。

## 构建

```bash
cd claude-go
go build -o /usr/local/bin/memd-mcp ./cmd/memd-mcp
```

## 加入 `.mcp.json`

项目级 `.mcp.json`（或 `claude mcp add`）示例：

```json
{
  "mcpServers": {
    "memd": {
      "command": "/usr/local/bin/memd-mcp",
      "args": [],
      "env": {
        "MEMD_URL": "http://127.0.0.1:8080",
        "MEMD_ACTOR": "claude-code",
        "MEMD_OWNER": "victor",
        "MEMD_TOKEN_FILE": "/home/victor/.config/memd/token"
      }
    }
  }
}
```

用 CLI 注册：

```bash
claude mcp add --transport stdio memd -- /usr/local/bin/memd-mcp
```

## 环境变量

| 变量 | 默认 | 说明 |
|---|---|---|
| `MEMD_URL` | `http://127.0.0.1:8080` | memd 服务地址 |
| `MEMD_TOKEN` | 空 | 可选裸 token；设置后优先于文件并发送 `Authorization: Bearer <token>`，不写入日志 |
| `MEMD_TOKEN_FILE` | `~/.config/memd/token` | token 文件路径；必须是 regular、非 symlink、owner-only（推荐 0600）且只含一个非空 token。显式配置无效时进程明确失败；只有默认文件不存在才匿名兼容 |
| `MEMD_ACTOR` | `claude-code` | 写入 `provenance.actor` |
| `MEMD_OWNER` | 同 `MEMD_ACTOR` | 写入 `owner_id` |

## 工具

| 工具 | 参数 |
|---|---|
| `memory_search` | `query_text`（必填）、`scope?`、`trust_min?`、`top_k?` |
| `memory_read` | `id`（必填）、`max_chars?` |
| `memory_feedback` | `id`（必填）、`signal`（必填，`used`/`wrong`/`stale`） |
| `memory_write` | `content`（必填）、`kind?`、`scope?`、`trust?`、`confirmed_scope?` |
| `entity_resolve` | `name`（必填） |
| `memory_promote` | `id?`、`candidate_id?`、`target_scope?`、`write_id?`、`actor?`、`action?`、`note?` |
| `memory_evaluate` | `candidate_id`（必填）、`actor`（必填）、`result`（必填，`pass`/`fail`）、`session_id`（必填）、`evidence?` |
| `memory_forget` | `id`（必填）、`reason?` |

`memory_read` 成功后会通过有界异步队列 best-effort 上报 `used`，来源为
`claude-code:memory_read`；显式 `memory_feedback` 使用 `claude-code:memory_feedback`。
Claude Code Stop hook 对回答中实际引用的记忆仍使用 `claude-code-hook`，因此读取与
引用采用可以分别统计。自动反馈失败不会改变读取结果。

约束：agent 通过 MCP 最多写 `observed` / `inferred` / `imported`；
`verified` 需要可复现证据，`authoritative` 需要 scope 权威权限，二者在适配器层直接拒绝。
`memory_write` 每次生成新的随机 `write_id`；需要幂等重试的批量导入请用 `memd-sync`。

### 晋升与复现（跨团队）

`memory_promote` 的 `action` 决定字段要求：

| `action` | 必填 | 说明 |
|---|---|---|
| 空（创建候选） | `id`、`target_scope`、`write_id`、`actor` | 目标域可写 `"system:LogDB"` 或 `[{kind,id}]` |
| `status` | `candidate_id` | 查询候选状态与已登记复现 |
| `approve` / `reject` | `candidate_id`、`actor` | 需要目标 scope 的 `scope_authority`；普通 agent 只有 `writer`，服务端返回 403 |

`memory_evaluate` 登记一条独立复现。`pass` 需要**非发布者**、独立 `session_id`，
且 `evidence.scope` 至少命中一个 `target_scope`；任一 `fail` 会阻止当前版本发布，
修改后必须生成新候选并重新累计复现。

`evidence` 结构：

```json
{
  "scope": [{"kind": "system", "id": "LogDB"}],
  "detail": "命令、代码版本、结果与日志引用"
}
```

### 删除记忆（不可逆）

`memory_forget` 调 `DELETE /v1/mem/record`，由适配器用 `user:<MEMD_OWNER_ID>`
（缺省 `user:<MEMD_ACTOR>`）作为 actor 发起：

| 场景 | 结果 |
|---|---|
| 记录 owner 本人 | 删除成功，返回 `deleted=true`、`write_id_removed`、`pending_removed` |
| 具备该 scope authority 的 team/CI | 删除成功（服务端授权表裁决） |
| 普通 agent 删别人的记录 | `isError: true`，服务端 403 `owner_or_authority_required` |
| id 不存在 / 重复删除 | `isError: true`，服务端 404 `not_found` |

删除会清理 `_memd/wid/<write_id>` 幂等键与 `_memd/pending/<id>`，因此同一
`write_id` 之后可以重新导入。promote 候选与复现记录作为审计数据**保留**，
响应里的 `promote_candidates_retained` 给出仍引用该记录的候选数量。

HTTP 4xx/5xx 统一返回 `isError: true`，文本带状态码与服务端 `message`/`error`/`reason`。
