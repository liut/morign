---
title: 'feat: 聊天轮次异步化（提交与消费分离）'
type: feat
status: active
date: 2026-12-30
origin: 会话头脑风暴（方案 B：提交与消费彻底分离；恢复模型=事件日志回放）
---

# feat: 聊天轮次异步化（提交与消费分离）

**配套前端计划：** Calisyn 仓库 `docs/plans/2026-12-30-001-feat-turn-async-client-plan.md`（两仓同级目录）。协议契约以本文为准。

## Summary

把 `POST /api/chat` 从"提交即消费"改为两段式：提交只申请轮次并返回 `turnId`（agent loop 转入后台 worker 执行），事件流由独立的 `GET /api/turns/{tid}/events` 提供，支持 `after=<seq>` 游标回放与实时跟随。连接由此变成可抛弃视图：断开不杀轮次，重进会话可追平进度，取消改为显式指令。

---

## Problem Frame

当前 `postChat`（`pkg/web/api/handle_convo.go`）在 HTTP handler 内同步跑 `loop.Run()` 并直写 ResponseWriter：连接生命周期 = 轮次生命周期。断线即整轮中止（`finishTurn` 记 cancelled/interrupted），客户端刷新后对未结束的轮次完全无感知，反向代理空闲超时会杀死长回答。

但异步原料已基本齐备：ChatTurn 状态机已有 `queued`；SSE 事件 ID 已是轮内序号（chunkIdx）；原始记录/ToolRecord 已用 `context.WithoutCancel` 与请求解绑；`docs/plans/2026-08-24-001` 已确立"任务即队列 + 进程内 worker + 崩溃恢复"先例。本计划把这三者接起来。

## Requirements

- R1. `POST /api/turns` 提交聊天轮次：准备上下文并创建轮次后**立即返回 `202 {turnId, csid}`**，不产生事件流、不开始执行；轮次以 queued 落库。
- R2. `GET /api/turns/{tid}/events` 事件流：先按 `after=<seq>` 回放事件日志，再实时跟随执行中的事件；SSE 事件 `id:` 即 seq；终态轮次的 done 事件（title/finishReason）由日志回放提供，流端点只在其后补 `[DONE]`。
- R3. 断线不影响执行：worker 的执行上下文与任何 HTTP 请求解绑；`finishTurn` 的 cancelled/interrupted 判定改以执行上下文为准。
- R4. `POST /api/turns/{tid}/cancel` 显式取消：queued 以条件更新置 cancelled；running 取消执行上下文并走现有 finishTurn 分类。
- R5. `GET /api/conversation/{csid}/turns` 查询会话轮次供前端重进时重连：默认返回未结束轮次（queued/running）；带 `since=<轮次id>` 游标时改为返回该会话中晚于该轮次的全部非取消轮次（未结束 + 终态），供前端发现「断线期间完成」的轮次并做一次回放补气泡。响应 `{turns: [{turnId, status, createdAt}]}` 按创建序。
- R6. 事件词汇不变：每条事件 data 仍是现有 ChatMessage JSON（delta/think、toolCalls、toolResult、modelFallback、error、done+title），前端处理器无需改写业务分支。
- R7. 崩溃恢复：重启时 running → interrupted（副作用可能已发生，不重跑）；queued 保留由 worker 继续领取。
- R8. 同会话串行：同一 session 同一时刻至多一个非终态轮次由 worker 执行；不同会话可并发。
- R8a. 执行中新提交不拒绝不抢占：同会话已有 running 轮次时，新提问照常 202 入队（queued），当前轮终态后按 FIFO 领取。「发送即取消」不存在；停止只经 cancel 端点。
- R9. 旧路径 `POST /api/chat`（流式/非流式）本期保留不动，供未切换客户端与频道侧继续使用；唯一例外是 U3 对 `webTurnKey` 幂等键 csid 派生的修复（R12），新旧路径同步生效；`handle_platform.go` 行为不变。
- R10. 事件日志有保留期：终态轮次的事件行按期清理，默认 7 天；会话删除时级联删除其轮次与事件行。
- R11. 提交幂等沿用现键机制（键的 csid 派生修正见 R12）：重复提交同一请求返回 202 既有 turnId，不重复入队（succeeded 不再内联返回答案，结果统一经 events 回放获得）。
- R12. 幂等键改从服务端权威 csid 派生：`webTurnKey` 现取原始入参 `param.GetConversionID()`（新会话时为空串），同一用户不同新会话发相同 prompt 会撞同一把键。attach 语义下这会让用户静默追到别的会话的轮次，必须改为 `ccr.cs.GetID()`（prepareChatRequest 之后必有权威值）。
- R13. 轮次执行输入持久化：提交时把 prompt、skills、mcps、regen、来源 IP 快照进轮次记录的 `Request` 列（jsonb，模型类型 `TurnRequest`）；worker 领取时凭快照重跑 `prepareChatRequest` 组装消息——排队轮次执行时才拉历史，才能看见前一轮的终答。
- R13a. 身份重建：执行上下文与请求解绑后，请求者身份按 `ChatTurn.OwnerID` 重建——注入最小 User（归属/工具策略/记录归套用）并按用户 OID 反查 Redis 中最新 token（缺失时经 IssueToken 兜底重签）；工具集过滤、keeper 判定与 MCP 两类 per-user 请求头（Authorization；Owner-Session 的 X-Owner-Id+X-Session-Id，后者还需会话锚点，Execute 已随 turn/convo 一并锚定）由此恢复。token 彻底不可得时记 Warn 并降级执行（OAuth 类工具将按服务端拒权处理）。
- R14. 新端点（提交/事件流/取消/轮次查询）一律要求登录身份，无登录 401；归属校验 OwnerID，他人轮次 403。旧路径的匿名姿态不变。
- R15. `POST /api/turns` 挂现有 AskRateLimit 限流组（与 `/chat` 同闸），事件流按用户限制并发订阅数。
- R16. 执行超时：worker 执行上下文按 `TURN_TIMEOUT` 限时，到点未终态按 failed 收尾并经 events 正常关闭。

## Scope Boundaries

- 单实例部署口径（与导入 worker 先例一致）。事件日志在 PG，天然多实例可读；进程内 fanout 是本期限制，多实例部署需 sticky 或轮询尾读，留给后续。
- 不做 WebSocket、不做消息级"状态重注水"（恢复模型已定为事件日志回放）。
- 不迁移 `handle_platform.go` 频道侧（已无 HTTP 流耦合）。
- 不做事件行级重试/断点重算（批量写失败的整体策略见 U2，非行级）。
- 旧流式路径的删除放在前端切换完成后的独立批次（Deferred to Follow-Up Work）。

## 接口契约（前后端对齐依据）

统一信封：成功 `{status: 0, t, result}`（HTTP 2xx）；失败 `{status: <code>, message}` 且 **HTTP 传输层状态与 status 一致**（新端点专用，供 axios 真状态码拦截；旧 `/chat` 的 apiFail「恒 200+信封」姿态不动）。

| 端点 | 成功 | 错误语义 |
|---|---|---|
| `POST /api/turns` | **202** `{result:{turnId, csid}}`（Proceed/attach/replay 一律 202） | 400 参数、401 未登录、403 归属冲突、409 同键异内容、503 存储不可用 |
| `GET /api/turns/{tid}/events` | 200 SSE（id=seq，心跳 `: ping`，尾帧 `[DONE]`） | 401/403/404（非法 tid 与不存在同义）、429 超并发流上限 |
| `POST /api/turns/{tid}/cancel` | **202** `{result:{turnId}}` | 401/403/404、409 非可取消态 |
| `GET /api/conversation/{csid}/turns` | 200 `{result:{turns:[{turnId,status,createdAt}]}}`；**新会话占位 ID / 已消失会话返回空列表**；带 `since=<轮次id>` 时额外含晚于该轮次的终态轮次 | 401 未登录、403 他人会话 |

归属规则：四端点要求登录身份（无登录 401）；轮次/会话按 OwnerID 校验，keeper 放行；事件日志超保留期时 events 端点以 Result 合成补帧。

## Key Technical Decisions

1. **新增 TurnEvent 模型。** `docs/convo.yaml` 增 `TurnEvent`（turnID, seq, data jsonb），`make codegen` 出模型与基础存储。唯一键 (turnID, seq)；重跑不复用旧 turnId（见决策 4），事件只追加不覆写。
2. **delta 批量落库，直播不等 PG；终态前强制 flush。** worker 内按 ~50ms/20 条聚合 INSERT，hub 广播即时；但 `finishTurn`（含 cancel、超时路径）之前必须同步 flush 最后一批并确认落库，否则事件流的尾读会永久缺尾。广播即时、日志异步批量、终态前同步——三句话是一个整体。
3. **执行权从 handler 移到 TurnWorker，queued→running 由 worker 领取翻转。** 领取用一条原子 SQL（条件 CAS + FOR UPDATE SKIP LOCKED，样板见 `corpus_x.go` ClaimImportTask），并排除已有 running 轮次的会话；领取成功后每轮一个 goroutine 派发执行（区别于 ImportWorker 的串行处理，为 R8 的跨会话并发）。取消注册表 `turnID → cancelFunc` 供 R4。
4. **提交端点复用幂等闸，但异步路径下闸门不再提前置 running。** `acquireTurn` 增异步模式：创建与可重跑分支统一只落 queued，queued→running 归领取方（决策 3）。分支映射：新轮次→202 新 turnId；succeeded→202 既有 turnId（前端经 events 取回）；queued/running→202 既有 turnId（attach 路径，替代今天的 409）。failed/cancelled 同键重跑改走 nonce 新建轮次（同 regen 机制）——事件唯一键 (turnID,seq) 决定了重跑不能续写旧轮次的事件时间线。归属不一致：turnGate 新增显式拒绝位，映射 403（今天的 turnGate 该分支与 attach 分支形状相同，不加拒绝位就会把他人 turnId 以 202 发出）。
5. **事件流先订阅后回放。** 顺序固定为：注册 hub 订阅（带缓冲开始缓存）→ 按页读日志回放 → 按 seq 去重叠区后透传缓存。先回放后订阅在交界处必丢事件，U4 的无空洞测试要求先订后读。
6. 心跳：跟随阶段每 15s 发 SSE 注释行（`: ping`），防代理空闲超时。

## 总体流程（示意，供评审，非实现规范）

```mermaid
sequenceDiagram
  participant C as Calisyn
  participant W as web/api
  participant Q as PG(turn+event)
  participant T as TurnWorker
  C->>W: POST /api/turns
  W->>Q: CreateTurn(queued, 含请求快照)
  W-->>C: 202 {turnId, csid}
  T->>Q: claim(queued→running, 原子)
  C->>W: GET /api/turns/{tid}/events?after=0
  W->>Q: 回放事件
  W-->>C: SSE id=1..n
  T->>Q: loop事件批量写入(终态前flush)
  T--)W: hub 广播
  W-->>C: SSE id=n+1..
  T->>Q: finishTurn(终态)
  W-->>C: done + [DONE]
```

## Implementation Units

### U1. TurnEvent 契约与轮次存储

- **Goal:** 事件日志的数据模型、请求快照列与全部存储方法。
- **Requirements:** R1, R5, R7, R10, R13
- **Files:** `docs/convo.yaml`（新模型 TurnEvent + ChatTurn 加请求快照列 Request）、`pkg/models/convo/*_gen.go`（codegen 产物）、`pkg/models/convo/turn_x.go`（TurnRequest/ChatMessage 协议类型下沉于此）、`pkg/services/stores/convo_x.go`（AppendTurnEvents 批量、ListTurnEvents(turnID, afterSeq, limit 分页)、ListSessionTurns(sessionID, since)、ClaimNextTurn、MarkTurnCancelled、DeleteTerminalTurnEventsBefore）、对应 `convo_x_test.go`（integration tag）
- **Approach:** TurnEvent 字段：TurnID oid、Seq int、Data ChatMessage（jsonb），唯一键 (turnID, seq)。ChatTurn 增 `Request`（jsonb，类型 `TurnRequest`：prompt/skills/mcps/regen/remoteIP），提交时写入；remoteIP 供 worker 路径的问答日志元数据。ClaimNextTurn：条件 CAS + FOR UPDATE SKIP LOCKED，且排除已有 running 轮次的会话（仿 ClaimImportTask，`corpus_x.go`）。MarkTurnCancelled 仅当 status=queued 生效，以影响行数判成败。清理方法 DeleteTerminalTurnEventsBefore(t) 供保留期扫描。会话删除级联补 TurnEvent：`dbBeforeDeleteSession`（`convo_x.go`）在删 ChatTurn 之前按 `turn_id IN (SELECT id FROM convo_chat_turn WHERE session_id=?)` 先删事件行。
- **Patterns to follow:** `docs/convo.yaml` ChatTurn/ToolRecord 条目；`corpus_x.go` ClaimImportTask；`convo_x.go` dbBeforeDeleteSession 级联。
- **Test scenarios:**
  - 批量追加后按 after=0/after=mid/after=max 回放，seq 严格递增无缺号
  - (turnID,seq) 重复写入返回 ErrDuplicate
  - ListActiveTurns 只返回 queued/running，按创建序，含 status 与 createdAt
  - ClaimNextTurn 并发两领取只取一条；同会话已有 running 时其 queued 不被领取
  - MarkTurnCancelled：queued 成功置 cancelled；running/终态返回未命中
  - Covers R7: 状态置 interrupted 后不再出现在轮次查询结果
  - 删除会话后 ListTurnEvents 为空（级联）
- **Verification:** `make test-stores` 绿；codegen diff 仅新增。

### U2. TurnWorker：队列、执行、取消

- **Goal:** 后台领取 queued 轮次执行 agent loop，事件双写 hub + 日志。
- **Requirements:** R1, R3, R4, R7, R8, R13, R13a, R16
- **Dependencies:** U1
- **Files:** 新 `pkg/services/turns/worker.go`、`hub.go`（进程内 fanout）、`cancel.go`（注册表）、`worker_test.go`、`hub_test.go`
- **Approach:** worker 循环：recover（running→interrupted）→ ClaimNextTurn（原子，同会话互斥）→ 每轮 goroutine 派发 → 由轮次记录重建 `stores.NewConversation` 与 ctx 锚点（`ContextWithTurnID` + `ContextWithConvoID`）→ **按 OwnerID 重建请求者身份（R13a：最小 User + token 反查/重签，频道侧 runMessage 同款）** → **凭请求快照重跑 `prepareChatRequest` 组装消息**（R13）→ 执行 ctx = WithoutCancel(bootstrap) + TURN_TIMEOUT → `agent.NewAgentLoop`（ToolExec/Chain/tracker 与 postChat 流式分支一致）→ 事件回调：seq 单调分配 → 批量日志 sink + hub 即时广播 → **终态前同步 flush 全部待写批量** → 生成 usage/标题事件并把 done（title/finishReason）作为最后一条日志行写入 → `finishTurn(ctx,…)`（判定逻辑不动，ctx 换执行 ctx）。done 只有 worker 这一个生产者，流端点不再合成标题（标题走 LLM 生成，handler 侧重复生成会每次重连多一次调用且标题漂移）。事件批量写失败：重试 3 次仍败则取消执行上下文、按 interrupted 收口（对齐 `handle_turn.go` 幂等记录 fail-closed 的姿态），禁止静默跳过。取消：queued 走 MarkTurnCancelled（R4）；running 查注册表 cancel。
- **Execution note:** 用 fake turnStore + fake loop（喂预置事件序列）先立 worker 状态机测试。
- **Patterns to follow:** `pkg/services/stores/import_worker.go`（Recover + waitOrDone，领取并发结构超出该先例，见决策 3）；`handle_convo.go` handleSSEStream 的事件分流逻辑（notice/toolResult/usage）搬为 sink 回调。
- **Test scenarios:**
  - 提交→领取→事件按 seq 落库与广播顺序一致；领取时消息组装反映当时最新历史
  - 同会话第二个 queued 不被领取直到第一个终态（R8）
  - 取消 running：loop ctx 被取消、finishTurn 记 cancelled；已发生工具调用时记 interrupted
  - 崩溃恢复：预置 running 行，recover 后为 interrupted 且被跳过；queued 行被正常领取执行
  - hub 无订阅者时事件仍完整落库；慢订阅者溢出只丢广播不丢日志
  - Covers R16: 轮次超时按 failed 收尾
  - 覆盖 R2 的 flush 契约：写终态前最后一批已落库（模拟批量未到期即收尾）
  - 批量写失败注入：重试耗尽后轮次按 interrupted 收尾，原始记录仍在
- **Verification:** 单元全绿；`make vet lint`。

### U3. 提交/取消/未结束轮次查询端点

- **Goal:** 三个自定义 handler 与路由注册。
- **Requirements:** R1, R4, R5, R11, R12, R14, R15
- **Dependencies:** U1, U2
- **Files:** 新 `pkg/web/api/handle_turns.go`、测试 `handle_turns_test.go`、`pkg/web/api/convo_basic.go`（响应类型）、`pkg/web/api/handle_turn.go`（webTurnKey 改用 `ccr.cs.GetID()`；turnGate 增拒绝位；异步模式不提前置 running）、`pkg/web/api/api.go`（limited 组挂新路由）
- **Approach:** `POST /api/turns`：绑定 ChatRequest → prepareChatRequest → acquireChatTurn（异步模式，三分支见决策 4；归属不一致→403）→ 快照随轮次落库 → 202 `M{turnId, csid}`。`POST /api/turns/{tid}/cancel` 调 MarkTurnCancelled/取消注册表：queued 命中→202；已 running→注册表 cancel；终态→409。`GET /api/conversation/{csid}/turns` 返回 R5 形状；不带 `since` 只列未结束轮次，带 `since=<轮次id>` 时列出该会话中晚于该轮次的全部非取消轮次（未结束 + 终态）。权限（R14）：四个端点无登录身份 401，他人轮次 403。限流（R15）：submit 注册进 `limited` 组与 `/chat` 共闸。webTurnKey 摘要与键的 csid 分量统一取 `ccr.cs.GetID()`（新旧路径共用该函数）。API 文档注释按现有 swagger 注释格式。
- **Patterns to follow:** `handle_convo.go` 的 regHI 注册与 apiFail 族；api.go limited 中间件组。
- **Test scenarios:**
  - 正常提交返回 202 且轮次为 queued（不出现提交即 running）
  - 同会话有执行中轮次时提交新提问：返回 202 且新轮次 queued 不开始执行；执行中轮次不受影响（R8a）
  - 同一用户两个不同新会话（入参 csid 均为空）发相同 prompt：键因 `cs.GetID()` 不同而互不命中，各自独立轮次（Covers R12）
  - 重复提交（同键）返回同一 turnId 且不重复入队（R11）
  - 提交命中他人同键轮次返回 403，而非 202（决策 4 拒绝位）
  - regen 提交生成新 turnId（nonce 路径不变）；failed/cancelled 同键重跑也生成新 turnId（决策 4）
  - cancel queued → 202 且不再被领取；cancel 终态 → 409；cancel 他人 → 403
  - active 按 csid 隔离，返回 status/createdAt
  - 带 since 游标：断线期间完成（succeeded）的轮次出现在返回列表中，更早的终态轮次不出现（R5）
  - 未登录访问四端点 → 401（R14）
- **Verification:** httptest 全绿。

### U4. 事件流端点 GET /api/turns/{tid}/events

- **Goal:** 回放 + 跟随 + 终态收尾的 SSE handler。
- **Requirements:** R2, R3, R6, R15
- **Dependencies:** U1, U2, U3
- **Files:** `pkg/web/api/handle_turns.go`（扩展）、`handle_turns_test.go`
- **Approach:** 首帧校验归属（R14）→ **先注册 hub 订阅（带缓冲）→ 按页（500 条/页）读 `ListTurnEvents(after)` 回放（SSE id=seq）→ 按 seq 去重叠后透传订阅缓存**（决策 5）→ 轮次未终态持续跟随，每 15s `: ping` → 终态后轮询一次日志补尾，done 事件按日志行原样回放（worker 已写入），流端点只补 `[DONE]` 再关闭。特例：终态轮次日志为空但 ChatTurn.Result 非空（保留期已清），以 Result 合成一条 delta（seq=1）+ done 再收尾，避免用户对着空白。按用户限制并发订阅数，超限 429（R15）。客户端断开只退订，不影响执行（R3 的验收面）。
- **Patterns to follow:** `writeEvent`；`replyCached` 的 SSE 头设置。
- **Test scenarios:**
  - 完成后接入：seq 0 回放全量含 done 行，末帧 [DONE]
  - 执行中接入：回放段与实时段无重复无空洞（故意在两段交界处注入事件）
  - after=尾部：只收到新增事件
  - 断连重连（after 游标）内容一致；断连期间 worker 不受影响跑完
  - 终态且日志已被清理、Result 非空：收到合成 delta + done，非空白
  - 同一用户订阅数超限 → 429
  - 不存在/他人/未登录 turnId → 404/403/401
- **Verification:** httptest 全绿。

### U5. 装配与保留期

- **Goal:** main/api 启动 worker，接入保留期扫描与配置项。
- **Requirements:** R7, R10, R16
- **Dependencies:** U2
- **Files:** `main.go`/`pkg/web/api/api.go`（生命周期）、`pkg/settings/config.go`（TURN_TIMEOUT、TURN_EVENT_RETENTION）、`docs/*.md`（环境变量说明）
- **Approach:** 与 ImportWorker 相同的启动/停止挂点；每小时扫描删除超期终态事件。
- **Test expectation:** 一条 settings 默认值断言（TURN_TIMEOUT、TURN_EVENT_RETENTION）；其余行为在 U1–U4 已覆盖。
- **Verification:** 本地起服务，curl 三段式（submit→events→cancel）走通；`make vet lint test-stores` 绿。

### U6. 轮中转向 steer（Phase 2，本期只留形状不实现）

- **Goal:** 用户在轮次执行中把话直接送进正在跑的那一轮（"我想错了，停下"由模型自己看见并罢手），而不是排队等它跑完。
- **Requirements:** R8a 的补集场景（Hermes `session.steer` 同款）。
- **Dependencies:** U2, U3
- **Files:** `pkg/web/api/handle_turns.go`（`POST /api/turns/{tid}/steer`）、`pkg/services/turns/worker.go`（steer 收件箱与排空点）、`agent/agent_loop.go`（迭代间注入钩子）。
- **Approach:** 每轮一个 steer 收件箱；注入点=**工具批次执行完、下一次模型调用前**，把文本作为一条 user 消息追加进 messages 再进下一轮迭代（对齐 agent loop 现有工具轮边界）。轮次因取消/结束未消费掉的 steer 交还为会话的下一条排队提问，不静默丢。事件面新增一类 steer 回执事件（前端把这条输入从"排队"位置挪进正在跑的气泡里）。
- **Test expectation:** 随实现补；本期验收=不实现，仅确认 loop 的工具轮边界可挂钩子、事件词汇可加类不破坏 R6 冻结（steer 事件走新 kind，不动既有 kind）。
- **Verification:** 本期不适用；启动实现前先复核本单元 Approach 仍成立。

## Deferred to Follow-Up Work

- 旧 `POST /api/chat` 流式分支下线与 `replyCached`/`handleSSEStream` 移除（等 Calisyn 全量切换且观察期后）。
- 多实例 fanout（Redis pub/sub 或 PG 轮询尾读）；届时订阅通道按 owner 隔离。
- 频道侧（wecom/feishu）改走 TurnWorker 统一队列。

## Risks

- **事件日志写入量**：delta 高频，批量落库缓解；保留期控制体量；订阅侧分页与并发流上限默认处理（U4）。上线后按 `convo_turn_event` 行数观察。
- **双路径过渡期语义漂移**：旧流式与新 worker 并存期间改事件语义必须双改。计划期内冻结 ChatMessage 词汇（R6）。
- **崩溃窗口丢尾部事件**：已按 interrupted 收尾，原始记录仍在；文档明确此语义。
- **webTurnKey 切换的一次性漂移**：发布当天，旧键（空 csid 派生）下已声明的轮次与新提交互不命中，同 prompt 可能各跑一轮；一次性、自愈，发布说明点名即可。
