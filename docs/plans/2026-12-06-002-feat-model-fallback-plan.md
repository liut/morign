---
title: 'feat: 主模型不可用时降级到备用模型'
type: feat
status: completed
date: 2026-12-06
origin: docs/plans/2026-12-06-001-feat-model-fallback-requirements.md
deepened: 2026-12-06
---

# feat: 主模型不可用时降级到备用模型

## Summary

给主聊天链路加一条有序的备用模型候选链：主模型调用失败时先判定失败性质，402 与 429 立即切换候选，其余失败先退避重试、耗尽后切换；切换时保留完整对话历史并向下游发出降级通知，主模型恢复后自动回切。编排放在 AgentLoop 层，配置走编号环境变量槽位。

---

## Problem Frame

模型配置是单一绑定的：`pkg/settings/config.go` 的 `settings.Provider` 把协议方言、URL、凭据、模型名焊在一起，`pkg/services/stores/llm.go` 的 `NewLLMClient` 在进程启动时把它固化进 `llm.config`，此后不可变。`pkg/services/agent/agent_loop.go` 的 `AgentLoopConfig.LLM` 只持有一个 `llm.Client`，进程生命周期内所有请求、所有 agent 轮次都走这一个模型。

配套的容错能力是零：`pkg/services/llm` 与 `pkg/services/agent` 中对 `429`、`402`、`retry`、`backoff` 的检索均无命中。模型调用失败即失败，没有重试、没有退避、没有第二条路。

更麻烦的是失败信号在到达决策层之前就丢了。`pkg/services/llm` 里所有上游 HTTP 错误都被拍平成字符串：

```go
// pkg/services/llm/openai.go:213 / :449，pkg/services/llm/anthropic.go:97 / :203
errMsg := fmt.Errorf("http %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
```

状态码只存在于错误文本里。要判断「这是额度耗尽（该换模型）」还是「这是上游抖动（该重试）」，只能靠字符串前缀匹配——而 `pkg/web/api/handle_platform.go:362` 的 `translateLLMErrorToUser` 已经在这么做了，且它连 429 与 402 都看不见。

于是主模型一次额度耗尽或上游持续 5xx，用户侧看到的就是一句「抱歉，发生了错误」。`pkg/web/api/handle_convo.go:264` 的 SSE 路径更彻底：收到错误直接 `break`，一条错误报文都不发，流照常以 `[DONE]` 收尾——前端无法区分「模型报错」和「正常答完」。

---

## Requirements

**候选链配置**

- R1. 主聊天链路支持配置一条有序的备用模型候选链，链上顺序即尝试优先级。
- R2. 链上每一级都是一份独立完整的模型标识（供应商、模型名）及其所需的接入信息（地址、凭据），允许跨供应商。
- R3. 未配置任何备用候选时，不发生模型切换、不发出降级通知；模型调用失败按 R6 退避重试**最多 2 次**后上报，并补齐 R20 的 SSE 失败反馈。这两项相对改造前是行为变化。
- R4. 候选链的配置形态与现有主模型配置保持一致（同一组字段语义），使用独立的槽位类型，字段不继承主模型配置的必填校验——缺槽即视为未配置而非加载失败。候选链由固定编号的槽位承载（编号从 1 连续，最大级数为编译期常量），运行时按**已配置的前缀**取用：某一级未配置完整，则该级及其后的槽位一律不生效。候选 0 恒为主模型，因此「链长为 1（只有主模型、无备用候选）」等价于未配置候选。

**失败性质判定**

- R5. 上游失败必须以可程序化判定的方式携带 HTTP 状态码与上游响应体中的结构化错误码（各 provider 的 error code / type 字段），供上层区分失败性质；不得依赖错误文本前缀解析。
- R6. 失败按「是否重试」与「是否降级」两个维度判定，规则见下方决策表。除 402 与 429 外，所有失败最终都走向备用候选；不存在「不降级」的失败分支。**唯一例外是客户端取消**（`context.Canceled`）——它不是模型故障，不重试也不降级（见收敛表 C7）。
- R7. 每个候选的失败最多重试 2 次（可配置，默认 2 次），重试仍失败才换下一级候选；退避策略与冷却窗口时长均可配置，并各自有默认值。402 与 429 不参与重试，直接换下一级候选。

**降级行为**

- R8. 降级只发生在两次模型调用之间，不在流式响应中途切换。
- R9. 切换后保留完整对话历史，包括已产生的工具调用与工具结果；不重建会话、不丢上下文。流中途失败后，备用候选接收的历史不含本次失败已产出的半截 assistant 文本。
- R10. 切换前已产出给用户的部分内容保留，不回滚。备用候选产出的答案作为**一条** assistant 消息落库并继续下发，不与半截文本合并为同一条。半截文本写入原始记录（`convo.Message`），不进入配对历史、不参与模型重放上下文。
- R11. 切换成功后，新一轮的重试计数从零开始。
- R12. 降级切换后对主模型设置冷却窗口；冷却窗口内的新请求直接使用当前降级候选，不回头试主模型。冷却的**触发范围**见收敛表 C9：只有模型侧不可用的失败才设冷却，请求自身的错误（400 类）不设。
- R13. 冷却窗口到期后在下一次用户请求到达时自动尝试主模型；成功则后续请求回到主模型，失败则重新进入降级流程并延长冷却。
- R14. 候选链逐级尝试；某一级不可用（本次运行中已被标记为不可用）时跳过并继续下一级。配置期的缺槽处理由 R4 的前缀规则承担，不在运行时重复判定。
- R15. 候选链耗尽后，本次请求以失败结束，并置进程级短冷却（默认 5 秒）；冷却期内**新发起**的请求直接快速失败，不重走整条链；在途请求不受影响。
- R16. 降级状态（冷却窗口、当前降级候选、不可用标记）由进程级的候选链状态持有者维护，不随请求结束消失；进程重启后回到主模型。

**通知与失败可见性**

- R17. 降级发生时向下游发出降级通知，含：原模型、原供应商、新模型、新供应商、触发原因、冷却剩余时间。凡本次请求实际由非主候选服务的，无论本次是否发生切换，都必须发出一次降级通知；冷却窗口内新发起的请求同样适用。
- R18. 恢复到主模型时向下游发出恢复通知。
- R19. 通知在切换瞬间发出，即在备用模型开始回答之前。此顺序保证在 Web SSE 路径成立；频道路径的独立消息位置由平台决定，见 Risks。
- R20. Web SSE 路径补齐失败反馈：最终失败时前端能收到明确的失败信息，可区分「模型报错」与「正常答完」。

**子 agent**

- R21. 子 agent 不单独配置候选链，复用同一份进程级候选链配置；该行为待子 agent 机制落地后再补验收示例，本特性不为子 agent 做代码改动。

**调用量上限与候选标记**

- R22. 一次模型调用（一个 agent 轮次）内跨整条候选链的上游调用总数受预算闸门约束，超出即判失败，不再继续下一级候选。闸门按**单次调用**计数，不跨轮次、不跨请求累计（作用域见收敛表 C10）。
- R23. 只有「凭据无效」「无权」「模型不存在」三类语义才把该候选标记为不可用并跳过，在进程存活期内不自动恢复。**主模型不参与打标**（见收敛表 C8）——否则主模型会在进程存活期内永久不可用，与 R13 的自动回切直接冲突。限流、服务端错误、超时、请求格式错误、上下文超限等不打标。

**本计划对 origin 的收敛**（C1–C6 已在规划期与作者确认；C7–C9 为文档评审期的收敛）

| # | 收敛点 | origin 原文 | 本计划 | 理由 |
|---|---|---|---|---|
| C1 | 流式已产出内容后的重试 | R6 表格未约束此情形 | 已产出内容后不重试同一候选，直接换候选 | 重试会把同一条回答的前缀再次推给用户 |
| C2 | 429 的两个子类 | R6：429 一律立即降级、不重试 | 重试维度统一（一律立即降级）；**分类**上仍区分额度耗尽与限流 | 分类区分用于 R17 的原因文案与冷却时长选择 |
| C3 | 额度耗尽的候选标记 | R23：额度耗尽永久打标、进程内不自动恢复 | 额度耗尽**不**永久打标，改为长冷却（默认 10 分钟），冷却到期后仍先试主模型 | origin 的 R13/R18 与成功标准要求「主模型恢复后自动回切，无需人工干预」；额度耗尽是最典型的降级原因，永久打标会让回切路径对它彻底失效 |
| C4 | 半截文本的落库位置 | R10：备用答案作为独立 assistant 消息落库，「不与半截文本合并为同一条」 | 半截写入原始记录（`convo.Message`），不进配对历史 | 「作为独立的 assistant 消息落库」在本仓结构上走不通：`pkg/web/api/prompt.go:136` 的 `historyMessages` 按 item 成对渲染，落两条同 prompt 的 assistant 会让模型侧历史出现重复用户轮次；`pkg/services/stores/conversation.go:151` 的 `AddHistory` 对同 User 的末条做去重，第二条会顶掉第一条。原始记录按 `(session, role, content, turnID)` 存储、无去重，能满足「不与半截合并」且不污染模型重放上下文 |
| C5 | R22 的预算公式 | R22：重试次数 × 链长 | 每候选尝试预算 × 链长 | 取字面 `MaxRetries × 链长` 会在只配主模型时把 R3 要求的「退避重试最多 2 次」压成 1 次，与 R3 冲突 |
| C6 | AE5 的读法 | AE5：第一级缺少凭据 → 跳过第一级、直接用第二级 | 读作**运行时**凭据无效（401/403）被标记后跳过；配置期缺槽按 R4 前缀规则处理 | origin 的 R4（前缀取用）与 AE5（跳过第一级用第二级）不可能同时成立。作者裁定取 R4：缺槽即整队从断点处失效 |
| C7 | 客户端取消的归属 | R6：不存在「不降级」的失败分支 | 客户端取消（`context.Canceled`）是 R6 的**唯一例外**：不重试、不降级、不打标，直接终止 | 取消是用户主动行为，不是模型故障；重试与降级都会白烧配额。既有复盘 `mcp-tool-call-context-canceled-masquerades-as-tool-failure` 记录的正是「取消必须与故障分流」 |
| C8 | 主模型是否参与不可用打标 | R23：凭据无效/无权/模型不存在则打标，进程存活期内不自动恢复 | 打标只适用于**备用候选**；主模型失败一律走冷却窗口，不打标 | 主模型一旦被打标就在进程存活期内永久不可用，与 R13「冷却到期后自动回切主模型」直接冲突——降级能力会退化成单向降级 |
| C9 | 哪些失败会给主模型设冷却窗口 | R12：降级切换后对主模型设置冷却窗口（无例外） | 冷却只在「模型侧不可用」类失败上生效（额度耗尽、限流、凭据无效、模型不存在、服务端错误、过载、连接错误）；**400 类的请求自身错误不触发冷却** | 主模型对某个超长 prompt 返回 `context_length_exceeded` 并不代表它不可用。冷却是进程级、不分用户的，给它设窗口等于让一个请求把主模型踢给备用供应商、并把同期所有用户的会话转发给第二个供应商（见 Risks 的跨租户行）。冷却到期后仍会再试主模型，回切路径不受影响 |
| C10 | 调用预算闸门的作用域 | R22：单请求跨整条候选链的上游调用总数上限为「重试次数 × 链长」 | 闸门按**单次模型调用（一个 agent 轮次）**计数，不跨轮次、不跨请求累计 | origin 的字面口径与本仓的 agent 多轮循环正面冲突：`MaxLoop` 默认 12（`settings/config.go:69`），一次带 4 轮工具调用的正常对话就是 4 次上游调用；按字面口径，链长为 1（未配备用）时闸门是 3，正常对话会在第 4 轮被判预算耗尽而失败——与 R3「未配备用部署的行为变化仅限退避重试与 SSE 失败反馈」直接冲突。闸门要约束的是**降级放大**（一个轮次里换了几轮候选），不是 agent 的工具轮数 |
| C11 | 没有备用候选时要不要设冷却 | R15：候选链耗尽后置进程级短冷却；R12：降级切换后对主模型设冷却（均无例外） | **只在存在可承接的备用候选时置位**：链长为 1（未配备用）的部署不设主模型冷却，也不设链耗尽短冷却 | 没有备用候选时，冷却窗口没有承接方：主模型冷却期内「用当前降级候选」无候选可用，链耗尽短冷却则会让一个请求的失败变成 5 秒内全体用户的快速失败。两处都发生在 R3 承诺「零语义变化」的部署类型上。链长大于 1 时行为不变 |

**Origin actors:** A1 运维者、A2 终端用户、A3 Agent 循环、A4 子 agent

**Origin flows:** F1 主模型不可用时降级、F2 主模型恢复后回切、F3 候选链耗尽

**Origin acceptance examples:** AE1（402 立即切换并发通知）、AE2（429 不重试直接切换）、AE3（历史含工具调用与结果）、AE4（冷却窗口内不试探主模型、到期后回切）、AE5（跳过不可用候选——读法见 C6）、AE6（链耗尽给出明确失败反馈）、AE7（未配置候选时只重试不切换）、AE8（400 重试至上限后换候选）、AE9（503 退避后重试同一候选）、AE10（切换后重试计数归零）、AE11（进程重启后回主模型）

---

## Success Criteria

承接 origin 的四条成功标准，逐条给出可判定的验收方式（单元级断言见各实现单元的「Test scenarios」，这里给的是端到端的判定口径）：

| # | 成功标准 | 怎么算做成了 | 落点 |
|---|---|---|---|
| SC1 | 主模型额度耗尽或持续 5xx 时，用户请求仍然得到完整回答，且用户能看出模型已被切换 | 注入一次 402（或 503 重试耗尽）后：同一次请求内用户收到备用模型的**完整**答案（不是半截），并收到一条带新模型标识与原因的降级通知；SSE 报文里能同时看到「降级通知」与「完整答案」 | U1 → U4 → U5（AE1、AE2） |
| SC2 | 主模型从故障恢复后，链路自动回到主模型，无需人工干预或重启 | 把时钟推进过冷却窗口后，下一个请求走主模型并收到 `restored` 通知；全程无人工操作、无进程重启 | U3 → U4 → U5（AE4、AE11） |
| SC3 | 未配置备用候选的部署不发生切换、不发降级通知；失败路径相对改造前的变化只有「退避重试最多 2 次」与「SSE 失败反馈」 | 未配置候选的部署：任何响应都不带 `modelFallback` 字段；主模型失败时上游调用次数为 1 + 最多 2 次重试；SSE 报文里出现失败反馈消息 | U2 → U4 → U7（AE7、R3） |
| SC4 | 失败性质判定不依赖错误文本匹配 | 同一个失败只改上游 `message` 文案、不改状态码与结构化错误码 → 判定结果不变；换供应商时维护对应的错误码映射表 | U1（U1 的错误分类测试场景） |

---

## Scope Boundaries

- Embedding / Rerank / Summarize 三条链路不做降级：Embedding 的向量维度与模型绑定无法跨模型替换；Rerank 已有「失败退回原结果」先例；Summarize 价值低。
- 不做同一供应商内的多凭据轮换——本项目的 provider 配置目前是单凭据模型。
- 不做跨进程、跨会话的持久化熔断状态；冷却与不可用标记只活在进程内。
- 不顺带修复流式路径丢失配置超时（`pkg/services/llm/openai.go:199` 与 `pkg/services/llm/anthropic.go:186` 硬编码 `http.Client{Timeout: 0}`）。代价是 R6 的「超时」分支在 Web 流式链路上几乎不可达，实际生效的是连接错误与 5xx。此缺口在 Risks 中记录。
- 不做 prompt cache 感知的切换——接受降级导致缓存失效、下一次请求全价重读历史的成本。
- 不做候选链的运行时热更新；改配置需重启进程生效。
- 本特性不为子 agent 做代码改动：子 agent 机制尚未落地，R21 只是候选链的配置约束声明。
- CLI 的本地交互（`main.go` 的 agent 子命令）保持单模型，不接入候选链。
- 不新增 SSE 事件类型名。既有 SSE 全部消息都是 `ChatMessage` JSON、靠字段存在性判别（见 `pkg/web/api/convo_basic.go` 的 `toolResult` 惯例），降级与失败沿用同一套判别方式。
- 不改造频道抽象层。频道侧的降级通知走既有的 `Channel.Send`，位置与线程归属由平台决定；不新增「话题内通知」接口。

### Deferred to Follow-Up Work

- **服务商提示的额度重置时间点**：部分服务商会在额度耗尽的错误信息里带上「额度何时重置」。当前计划不解析该字段，额度耗尽一律按固定 10 分钟冷却。后续可解析上游给出的重置时间点，让冷却对齐真实的恢复时刻，避免在明知不会恢复的窗口里反复试探。
- 失败尝试的 token 归集：`UsageRecord` 只在 `event.Done` 分支写入（`pkg/web/api/handle_convo.go:304`），失败的那次调用没有终止事件，其 usage 不落库。改造前的失败调用同样不落库，本计划不引入回归，但要归集降级链上的成本需另做。
- 跨供应商降级的信任等级约束：当前候选链允许任意跨供应商切换，会话与工具结果整段转发给第二个供应商。风险记录在 Risks，需求侧约束另议。
- 前端对降级通知与失败消息的渲染：后端先定协议形状（见「对外协议形状」），前端改造在另一个仓库。
- 频道侧的话题内通知能力：给 `Channel` 增加可选接口（如 `ThreadNotice`），让飞书能把降级提示留在话题线程内、企微无此能力时回落 `Send`。本期不做。
- **按 owner 隔离冷却与降级状态**：当前的冷却窗口、降级候选与不可用标记都是进程级、不分用户的——一个请求触发的降级会影响同一进程内的全部用户，并把它们的内容转发给第二个供应商。多租户部署需要把状态按用户（或租户）分桶。
- **候选级的能力档位**：跨供应商降级时，备用供应商的模型会驱动工具调用（含写类与 keeper 类），而工具授权只按用户角色判定、不区分供应商。本期不做隔离，后续可给候选加一个「能力档位」声明（跨供应商候选默认禁用写类工具）。
- **降级审计记录**：需要能事后回答「哪个会话的哪些内容被转发给了哪个供应商」。本期的结构化日志能回答模型层面的事实（谁、何时、从哪个供应商切到哪个、什么原因），但不覆盖内容归属。

---

## Context & Research

### Relevant Code and Patterns

- **LLM 出口**：`pkg/services/agent/agent_loop.go` 是唯一 LLM 出口，两个调用点 `:73`（流式 `StreamChat`）与 `:125`（非流式 `Chat`），失败即整体收敛（`:74-77` / `:126-128`）。`AgentLoopConfig.LLM llm.Client` 是唯一注入点。
- **AgentLoop 生命周期**：每请求一实例。三个构造点：`pkg/web/api/handle_convo.go:142`（Web）、`pkg/web/api/handle_platform.go:212` 与 `:311`（频道流式/非流式）、`main.go:235`（CLI）。
- **非流式没有事件通道**：`AgentLoop.RunNonStreaming` 返回 `(string, error)`（`agent_loop.go:119`），不产出任何事件。既有先例是 `AgentLoopConfig.OnToolResult` 回调（`:30`、`:140-144`）——非流式侧的信息一律走回调，不走事件流。降级通知在非流式路径同样需要一条回调出口。
- **对话历史载体**：`AgentLoop.Run` / `RunNonStreaming` 的 `messages []llm.Message` 形参就是唯一的重放载体。工具调用与结果在 `pkg/services/agent/tool_executor.go:62`（assistant 带 tool_calls）与 `:109`（tool 结果）就地追加进该切片，下一次 LLM 调用原样带上——同一请求内的「重放同一份历史」天然成立（AE3）。流失败时该切片尚未追加本轮的半截 assistant 文本，R9 天然成立。
- **`answer` 跨轮累积**：`pkg/web/api/handle_convo.go:288` 的 `answer += event.Delta` 没有轮次边界——agent 循环每一轮的 delta 都进同一个缓冲。降级时若直接清空该缓冲，会连带丢掉前几轮已成功产出的文本。半截的处置必须按**尝试边界**切分，而不是清空整个缓冲。
- **错误传播链**：所有 LLM 错误都被 `fmt.Errorf("%w")` 包过（`agent_loop.go:75` / `:127`），`errors.As` 可穿透，无需改动传播链。
- **provider 实现**：`pkg/services/llm/openai.go` 同时服务 openai / openrouter / ollama（`pkg/services/llm/client.go:46`），`pkg/services/llm/anthropic.go` 服务 anthropic。错误拍平在 4 处：openai `:213`（流）、`:449`（非流），anthropic `:97`（非流）、`:203`（流）。流式两处只读 1024 字节 body（`:211` / `:201`）。
- **供应商名与方言不是一一对应**：`llm.NewClient` 把 `openai` / `openrouter` / `ollama` 都映射到同一个 openAI provider 实现（`pkg/services/llm/client.go:45-48`）。对外的「供应商」取配置里的 `Type`（用户视角，如 `openrouter`），方言是内部概念不外露。
- **配置加载**：`pkg/settings/config.go:126` 的 `init()` 调 `envconfig.Process("Morign", Current)`，失败只 `log.Printf` 不退出。`envconfig v1.4.0` 的三个已实测行为（见 `envconfig.go:99` 与 `:194-197`）：嵌套 struct 会展开为 `MORIGN_<PREFIX>_<FIELD>`；字段写了 `envconfig` tag 时，该 tag 值会作为**不带前缀的裸名**再查一次（`MORIGN_INTERACT_MODEL` 缺失时读裸 `MODEL`）；`required:"true"` 缺失会在第一个缺失处 return，使后续字段全部不再赋值（`:207-212`）。**槽位类型的内层字段因此不写 `envconfig` tag**，靠外层字段的 tag 提供编号前缀——内层无 tag 则 `Alt` 为空，不会裸名回退，各槽位互不串扰。代价是内层键名由字段名派生（`APIKey` → `APIKEY`），与主模型的 `API_KEY` 拼写不同。
- **SSE 写出**：`pkg/web/api/handle_convo.go:209` 的 `writeEvent` 用 `eventsource.WriteEvent` + Flush，`eventsource.Event.Type` 从未设置（恒为 `message`），所有消息靠 JSON 字段区分，`id` 用递增的 `chunkIdx`。
- **对外消息结构**：`pkg/web/api/convo_basic.go:39` 的 `ChatMessage`（驼峰 tag）。`toolResult` 事件确立了「嵌套对象 + 字段存在性判别」的形状惯例。
- **落库的三条路径**：`pkg/web/api/handle_convo.go:342` 的 `rnr.Persist` 写配对历史（`event_adapter.go:29` 的 `appendMessage` → `conversation.go:151` 的 `AddHistory`，按 `(session, role, content, turnID)` 去重）；`event_adapter.go:70` 的 `appendMessage` 写原始记录（无去重）；`handle_turn.go:100` 把 `answer` 存进轮次 `result`，供幂等重放（`handle_convo.go:219` 的 `replyCached`）回放。
- **历史配对**：`pkg/web/api/prompt.go:136` 的 `historyMessages` 按 item 成对渲染 user/assistant，落两条同 prompt 的 assistant 会让模型侧历史出现重复的用户轮次。
- **频道错误文案**：`pkg/web/api/handle_platform.go:362` 的 `translateLLMErrorToUser` 是纯 `strings.Contains` 文本匹配，看不见 429 与 402。
- **频道消息语义**：`pkg/models/channel/channel.go:12-20` 的 `Channel` 接口把 `Reply`（应答提问）与 `Send`（主动消息）定义为两种语义。企微 WS 的 `Send` 是主动消息（`pkg/services/channels/wecom/websocket.go:469`，要求 `chatID`），飞书 WS 的 `Send` 往 `chatID` 发新消息（`pkg/services/channels/feishu/websocket.go:153`）而 `Reply` 是话题内回复（`:124`）。企微 HTTP 的 `Send` 直接复用 `Reply`（`pkg/services/channels/wecom/wecom_http.go:291`），三者行为又不同。
- **组合根与注入路径**：`pkg/web/api/api.go:66` 的 `newapi` 构造 `api.llm`（`:101` 调 `stores.NewLLMClient`），`:117` 的 `Strap` 在 `:199` 调 `InitChannels(router, &a.preset, a.sto, a.llm, a.toolreg)`，频道侧存为 `channelHandler.llm`（`handle_platform.go:31`）。进程级单例的既有惯例有两种：显式注入（`a.llm` 这条）与包级 `sync.Once`（`stores.GetLLMEmbeddingClient()`）。本计划取显式注入——包级单例会破坏「持有者为 nil 时行为完全一致」这个可测边界，也会让 agent 包的单元测试互相污染。
- **client 构造**：`pkg/services/stores/llm.go:73` 的 `NewLLMClient(*settings.Provider)` 是唯一的 client 工厂。注意 `pkg/services/stores/llm.go:59` 的 `initLLMClient` 在构造失败时 `os.Exit(1)`——备用候选构造失败必须走另一条路径。
- **测试风格**：`pkg/services/llm` 与 `pkg/services/agent` 均为纯标准库（无 testify），表驱动 + `t.Errorf`。`pkg/services/agent/agent_loop_test.go:15` 起有 4 个手写 `llm.Client` mock（`singleSeqMock` / `multiSeqMock` / `chatMock` / `multiChatMock`）。`pkg/services/llm/openai_test.go:61` 用 `httptest.NewServer` 造假上游，`:352` 已有错误路径测试（只断言 `err != nil`，不检查内容）。`pkg/web/api/handle_convo_test.go:451` 有 `ssePayloads` helper 切分 SSE 报文。`pkg/settings/config_test.go:11` 有 `processConfig` helper 用 `t.Setenv` 造 `MORIGN_*` 变量。
- **上游以 200 返回错误的两条既有路径**（评审核实）：OpenAI 方言的 `parseStreamResponse` 对 `choices` 为空的分片直接 `continue`（`openai.go:304-307`），OpenRouter 以 200 + `{"error":{...}}` 返回错误时既不报错也不产出内容；Anthropic 的 `handleStreamEvent`（`anthropic.go:346`）的 `default` 分支只记日志（`:474`），SSE 的 `error` 事件被当成未知事件忽略。两条都把上游错误吞成一段空流——没有错误就没有降级。
- **错误路径的既有落盘点**：`openai.go:210` 与 `anthropic.go:196-198` 把完整请求体（含会话历史与工具定义）打到 stdout，`openai.go:204` / `anthropic.go:190` 把它写进结构化日志；`pkg/web/api/api.go:255` 把 `err.Error()` 放进 HTTP 响应体的 `message`，`pkg/web/api/handle_turn.go:110` 把它写进轮次 `result` 落库，`pkg/web/api/handle_platform.go:362` 的 `translateLLMErrorToUser` 把它翻译成用户可见文案。
- **运行测试**：`make test-models` 与 `make test-stores` 有 make target，但 `llm` / `agent` / `web/api` / `settings` 四个包没有，需手工 `go test`。

### Institutional Learnings

- `docs/solutions/logic-errors/mcp-tool-call-context-canceled-masquerades-as-tool-failure.md`：取消必须与故障分流。本计划把 `context.Canceled` 放在分类器的最前面单独摘出，不进重试也不进降级——否则一次用户取消会烧掉整条候选链和配额。同一篇记录了「ctx 取消即超时」的免费午餐在 Web 链路上不成立，以及「决策被自己推翻」的先例（`2026-10-29-001` 的超时决策前提不成立，由 `2026-11-13-001` 修正）。
- `docs/solutions/logic-errors/anthropic-stopreason-lost-tool-calls-sse.md`：一轮结束的同一个事件必须同时带 `Done` + `StopReason`，下游不依赖跨事件拼凑。降级与恢复通知因此设计为自包含的独立事件，不与其它事件组合推断。
- `docs/solutions/logic-errors/anthropic-usage-not-persisted.md`：`UsageRecord` 只在 `event.Done` 分支写入，失败尝试的 usage 静默丢失。本计划不引入回归，成本归集另议。
- `docs/solutions/runtime-errors/streaming-reply-multiple-startstream.md`：stream 生命周期由同一层拥有，`StartStream` 在循环外只调一次。频道侧的降级通知必须走独立消息通道，不得在迭代里再开一个 stream。
- `docs/solutions/logic-errors/executeToolCallLoop-deduplication.md`：两处近似实现必然分叉，重试/降级/通知逻辑必须落在共享层并由两侧 handler 委托，不能各写一份。本计划的文案表因此统一由 `pkg/web/api` 一处持有，而不是 agent 与 web 各一份。
- `docs/solutions/logic-errors/wecom-http-missing-dedup.md`：「命中即丢弃」式闸门必须先回答「被拒的这次请求去哪里了」。R15 的链耗尽短冷却是**用户可见的快速失败**，不是静默丢弃。

### External References

- OpenAI 错误码总表：https://platform.openai.com/docs/guides/error-codes/api-errors —— **官方错误码表里没有 402**，额度类错误的 `error.type` 是 `insufficient_quota`，具体原因在 `error.code`（`credit_balance_exhausted` / `organization_spend_limit_exceeded` / `project_spend_limit_exceeded` / `api_key_spend_limit_exceeded` / `organization_usage_limit_exceeded`）。402 是第三方 OpenAI 兼容网关自造的。
- OpenAI 限流与 Retry-After：https://platform.openai.com/docs/guides/rate-limits —— `Retry-After` 只出现在临时限流 429 与过载 503，**额度/账单类 429 不带该头**；官方原文「Retrying billing, spend, or quota errors won't restore API access.」
- Anthropic 错误：https://platform.claude.com/docs/en/api/errors —— `error.type` 取值 `invalid_request_error` / `authentication_error` / `permission_error` / `not_found_error` / `rate_limit_error` / `api_error` / `overloaded_error` / `billing_error`(402)；新版另有 `error.details.error_code`（官方要求「branch on `error_code` rather than on `message`」），额度类码含 `enforced_spend_limit_reached`(429) / `linked_organization_spend_limit_reached`(402) 等。
- OpenRouter 错误：https://openrouter.ai/docs/api-reference/errors —— `error.metadata.error_type` 是跨 skin 稳定的归一化类型（`payment_required`=402、`rate_limit_exceeded`=429、`context_length_exceeded`=400、`provider_overloaded`=503 等）；`error.metadata.provider_code` 是上游原始码。
- Go 生态做法：`openai/openai-go` 与 `anthropics/anthropic-sdk-go` 的内建重试只看 HTTP 状态码，**不区分 429 内的 quota 类与 rate-limit 类**，额度耗尽会被无谓重试——这正是本项目要自建错误分类层的直接理由。`tmc/langchaingo` 的 `llms/errors_mapper.go` 提供了 `quota_exceeded` 与 `rate_limit` 分开的归一化骨架，本计划的分类枚举参考它。
- 退避基线：`cenkalti/backoff/v5`（initial 500ms、factor 1.5、jitter 0.5、max 60s）、AWS「Exponential Backoff and Jitter」的 full jitter、`openai-go` 的 `0.5s * 2^n` + `delay/4` 抖动。
- 流式重放禁忌：OpenRouter 文档「Failover also stops once part of the answer has reached you」；业界共识是一旦有可见 token 送达，重放会重复前缀。

---

## Key Technical Decisions

- **降级编排放在 AgentLoop 层，`llm` 包只补结构化错误类型**：本项目的 client 在构造期就固化了 model/provider，没有可换绑的 provider 路由层，AgentLoop 层编排的改动路径最短，也贴合「AgentLoop 是唯一 LLM 出口」的现状。冷却窗口、当前降级候选与不可用标记等进程级状态不由 AgentLoop 实例持有（AgentLoop 每请求新建），而由一个进程级的候选链状态持有者维护，随组合根构造并注入。
- **状态分两层：进程级共享、请求级局部**：进程级（持锁）只有主模型冷却截止时间、当前降级候选指针、已标记不可用的候选集合、链耗尽短冷却截止时间。请求级（不持锁，在 AgentLoop 每次 `Run` 的局部状态里）有当前候选序号、本候选已重试次数、**本次模型调用内**累计的上游调用数。R11 的重试计数归零与 R22 的预算闸门都是**单次调用**语义，放在共享状态里会被并发请求互相清零与消耗。
- **不用「链游标」这个进程级单值**：并发下两个请求分别停在不同候选时，「当前候选是谁」无法定义，且「单调向前」与「恢复时归位」本身矛盾。改为两条规则——每请求的候选序列由请求局部状态推进；共享状态只回答 R12/R13 的一个问题「冷却窗口内新来的请求用哪个候选」，取「**当前降级候选指针**（最近一次实际服务的候选），跳过其中已打不可用标记的候选；指针为空时取候选列表里第一个未被标记不可用的非主候选」。指针在每次切换时更新，不是被请求「推进」的游标，因此天然并发安全。恢复语义由「主模型冷却截止时间被清零」表达。**为什么以指针为起点而不是链首**：5xx 这类失败不打不可用标记，若冷却期内的每个新请求都从链首起步，一个持续 5xx 的第一备用会被每个请求重试满 3 次（多耗 3 次上游调用与约 1.5 秒延迟），恰好发生在上游已经劣化时——与冷却机制「别再打坏上游」的初衷相反。以指针为起点，只有第一个遇到它的请求付这笔税。
- **加代次（epoch）保护，避免并发请求互相推翻状态**：持有者维护单调递增的 epoch。`Acquire` 返回 epoch 与本次选中的候选；**epoch 只在主模型冷却窗口被置位时递增**（每次置位 +1），其余状态变化不动它。失败上报携带 epoch：epoch 落后于当前值的失败上报**只更新该候选自身的不可用标记，不改冷却窗口与降级候选指针**。否则请求 A（用备用候选）的迟到失败会把请求 B 刚达成的「主模型已恢复」重新推回降级，用户侧会先看到「已恢复」再看到「已降级」两条矛盾通知。**主模型的成功上报不受 epoch 保护**：它是单调改善信号，任何在途的主模型成功都允许清冷却并发恢复通知——否则一个滞后的成功上报会被整条丢弃，主模型明明已经恢复却要再等一个冷却窗口，SC2 的「自动回切」在并发下就失效了。恢复通知的幂等由「冷却是否处于置位状态」保证（已清则不发第二条），不用 epoch。
- **只有主模型自身的失败才设置主模型冷却**：备用候选失败只更新该候选的不可用标记，不重置主模型的冷却窗口。
- **锁只覆盖状态读写**：退避等待与上游调用都在锁外进行，否则最长 5 秒的退避会把并发请求全部堵住。
- **`Acquire` 在同一临界区内完成一次一致快照**：读冷却截止时间、读不可用集合、选候选、判定「本次是否由非主候选服务」必须是一次原子操作，避免通知判定与不可用标记更新之间出现错配。
- **失败性质分类放在 `llm` 包，决策放在 `agent` 包，文案放在 `pkg/web/api` 包**：三层各有归属——分类需要 provider 方言知识（哪个 error code 属于额度耗尽），与 provider 实现同处一包最自然；「重试还是换候选」是策略，属于编排层；用户可见文案属于展示层，统一由 `pkg/web/api` 一处持有（Web SSE 的 `error.message`、Web 非流式的失败文案、频道的 `FinishStream` 文案、降级通知的 `message` 全部查同一张表），避免两处文案表漂移。agent 产出的事件里带**类别码**而非成品文案。
- **provider 错误码表就近放在各 provider 文件**：OpenAI 码与 OpenRouter 的 `error.metadata.error_type` 放在 `openai.go`，Anthropic 码与其文本兜底（`credit balance is too low`）放在 `anthropic.go`；`llm/errors.go` 只留结构化错误类型、归一化类别枚举与通用状态码兜底。文本兜底不放在跨 provider 的公共文件里——否则它就是新版的字符串匹配，且会随供应商文案变化持续腐化。
- **结构化错误不携带上游响应体原文**：只携带 HTTP 状态码、provider 的结构化错误码与归一化类别。理由是响应体会经三条路径外泄——`finishTurn` 把 `runErr.Error()` 写进轮次 `result` 字段落库、非流式路径 `apiFail` 把 `err.Error()` 放进 HTTP 响应体、频道路径的默认分支把错误文本展示给最终用户。账号与密钥片段可能随之进入 PG、HTTP 报文与频道可见文本。完整 body 仍留在日志侧（现状 `logger().Warn(..., "respBody", ...)` 已这么做）。
- **失败性质分类的判定顺序**：额度类码表 → 限流类码表 → 状态码（429 与 402 直接归位）→ 上游 message 文本兜底（Anthropic 的「credit balance is too low」长期以 400 + `invalid_request_error` 返回，只能靠文本识别）。跨 provider 的额度类判据集合：OpenAI 的 `insufficient_quota` / `credit_balance_exhausted` / `organization_spend_limit_exceeded` / `project_spend_limit_exceeded` / `api_key_spend_limit_exceeded` / `organization_usage_limit_exceeded`；Anthropic 的 `billing_error` / `enforced_spend_limit_reached` / `contract_spend_limit_reached` / `linked_organization_spend_limit_reached`；OpenRouter 的 `payment_required`。每新增一个 provider 供应商需维护对应映射表。
- **裸 429（无结构化错误码）归限流类**：网关与代理场景下 429 可能不带错误体。判定顺序里的状态码兜底必须把 429 直接归到限流类，否则它会落进「未识别 → 重试」，违反 C2 的「429 一律立即降级」。
- **R23 的打标按语义而非字面状态码**：origin 的 R23 把「凭据无效、无权、模型不存在、额度耗尽」四类语义括注在 401/403/404/402 之后。本计划按语义实现，但额度耗尽例外（C3）——它走长冷却而非永久打标。
- **额度耗尽用长冷却而非永久打标**：默认 10 分钟，可配置。这是「主模型恢复后自动回切」能力与「不白白试探已知不会恢复的模型」之间的取舍；额度通常按小时或按天刷新，60 秒后试探基本是白试。冷却到期后下一个请求仍先试主模型，恢复了就发恢复通知。
- **候选链配置用编号环境变量槽位，绕开 envconfig 的裸名回退**：envconfig v1.4.0 对写了 `envconfig` tag 的字段会在前缀查找失败时用该 tag 值作**不带前缀的裸名**再查一次，多个槽位共用同一 tag 时会全部读到同一个裸名。方案是槽位类型的内层字段**不写** `envconfig` tag，由外层字段的 tag 提供编号前缀（`Fallback1 Slot \`envconfig:"FALLBACK_1"\``），内层键名由字段名派生。代价：内层键名是 `MORIGN_FALLBACK_1_APIKEY`（字段名 `APIKey` 派生），与主模型的 `MORIGN_INTERACT_API_KEY` 拼写不同，`.env.example` 需写明。槽位「有效」的判定是「模型名非空且（URL 或 APIKey 至少一个非空）」，半配置槽位视为未配置。
- **配置期缺槽按前缀截断，运行时凭据无效按标记跳过**：这两件事都由 origin 规定但用了同一句「缺少凭据」，本计划按 C6 拆开。配置期：槽位未配置完整则该级及其后都不生效（无备用候选等价于未配置）。运行时：凭据被拒（401/403）按 R23 打标，该候选在进程内被跳过。
- **备用候选的 client 在组合根预构造**：构造即校验 provider 方言可用性，不在失败时才懒建。构造失败（不支持的 provider 等）把该槽位降级为「未配置」并跳过，**不得 `os.Exit`**——主模型的 `initLLMClient` 有 `os.Exit(1)`，备用候选不走那条路径。
- **单一真源：持有者的候选 0 就是 `api.llm` 那个实例**：组合根把已经构造好的主 client 传给持有者构造器，不另造一份。持有者非 nil 时 `AgentLoopConfig.LLM` 被忽略，该字段仅为 CLI 与单元测试的 nil 路径保留。
- **持有者的三种状态要分清**：持有者为 nil（CLI 与旧单测）= 完全不重试，行为与改造前一致；持有者非 nil 但无备用候选（服务端未配备用）= 退避重试、不切换、不发通知；候选链非空 = 全功能。空链与 nil 的语义不同，实现时不能混。
- **重试发生在单个候选内部，降级发生在候选之间**：一个候选的失败先在同一候选上退避重试（至多 2 次），仍失败才取下一级候选。切换成功后重试计数从零开始（R11）。流式已产出内容后不重试，直接换候选（C1）。
- **跨方言切换前清洗历史里的 thinking 块**：`llm.Message.Thinking` 随历史一起重放（`types.go:23` 的 `reasoning_content`），而 Anthropic 方言把 thinking 还原成 `type:"thinking"` 内容块（`anthropic.go:639-657`）——本仓的 `anthropicContentPart` 结构体没有 `signature` 字段，无签名的 thinking 块会被 Anthropic 以 400 拒绝；反方向把 OpenAI 形态的 `reasoning_content` 发给 OpenAI 兼容端也不被识别。跨供应商切换时原样重放，第一个备用候选很可能首个请求就 400（`invalid_request`），失败文案对用户只是「参数错误」。因此：**目标候选与失败候选不是同一家供应商时，重放前清空历史中 assistant 消息的 thinking 字段**——thinking 是模型自己的推理，备用模型会重新推理，丢掉不影响对话连续性。工具调用与结果的方言转换由既有转换层负责（`toAnthropicInputParts` 已处理 tool_calls → tool_use）。
- **调用预算闸门按单次模型调用计数，不跨 agent 轮次**：每候选最多尝试 `MaxRetries + 1` 次（默认 3 次 = 1 次初始 + 2 次重试，贴合 R6 的「重试 1–2 次」与 R7 的「最多重试 2 次」），同时设跨全链的总闸门 `每候选尝试预算 × 链长`（默认 3 × 链长）。总闸门先耗尽即判失败，不再继续下一级候选。**闸门的作用域是「一次 LLM 调用的候选尝试序列」，不是整个请求**（C10）——`MaxLoop` 默认 12（`settings/config.go:69`），一个带 4 轮工具调用的正常对话就有 4 次上游调用；按整请求计数会把正常对话判成预算耗尽。闸门要约束的是**降级放大**（一个轮次里换了几轮候选），不是 agent 的工具轮数。
- **退避用指数退避 + jitter，尊重 Retry-After**：基数默认 500ms、倍数 2、抖动 ±25%、单次上限 5s，均可配置。上游返回 `Retry-After` 时取 `max(Retry-After, 本地退避)`，但仍受单次上限约束（超过即不等，直接换候选）。退避用 `time.Timer` + `select` 监听 `ctx.Done()`，不使用 `time.Sleep`。
- **冷却窗口默认 60 秒、额度耗尽的长冷却默认 10 分钟、链耗尽短冷却默认 5 秒**，均可配置。冷却与不可用标记只活在进程内，进程重启回主模型（R16）。**没有备用候选（链长为 1）时两种冷却都不置位**（C11）——冷却窗口的前提是有候选可以承接，否则主模型冷却期内无候选可用、链耗尽短冷却会让一个请求的失败变成 5 秒内全体用户的快速失败。
- **降级与恢复通知走两条通道**：流式走 `llm.Event` 的新增独立字段（自包含、`Done=false`），保证 R19 的事件顺序；非流式走一个与既有 `OnToolResult` 同形的回调——`RunNonStreaming` 不产出事件，非流式侧的信息只能走回调。**R17 的「必须发出」在两条非流式链路上都成立**：Web 非流式把回调收到的通知挂进响应体的可选字段（`ChatMessage` 已有同类可选字段的惯例），频道非流式把回调收到的通知作为一条独立消息发出。
- **通知事件不得进入持久化路径**：`llm.Event` 同时是持久化载体，`runner.Persist` → `event_adapter.go:37` 按 `Author` 分支落库，非 user 的 Author 会创建一条 `HistoryItem{Assistant: event.Delta}` 并触发 `AddHistory` 的同 User 去重。降级通知事件的 `Author` 取一个非 assistant 的固定值，并带一个显式的「通知事件」标记；**拦截点放在持久化适配层的入口**（`historyAdapter.AppendEvent`），一处生效、所有调用点默认安全——落库入口有五处（Web 流式两处、Web 非流式的 `OnToolResult` 一处、频道侧两处），靠调用点自觉跳过必有一处漏。
- **半截文本由失败事件携带，缓冲切分由消费方持有**：`handle_convo.go:288` 的 `answer` 跨工具轮累积无边界，直接清空会连带丢掉前几轮已成功的文本；而 agent 层本身**不持有** `answer`（`agent_loop.go:73-87` 只把 `event` 原样透传给下游，`answer` 的累加发生在 web 层），agent 无从记录「起点偏移」。因此由 agent 在降级 / 失败事件里带上**本次尝试已产出的文本**（delta 与 think 各一份），消费方按其长度从自己缓冲的尾部截断——失败尝试一定是最后一次产出，尾部截断即精确切分。这样缓冲的所有权留在持有它的层，agent 不需要知道下游怎么缓冲，也不需要新增一类「边界标记」事件。
- **半截文本写原始记录，不进配对历史**：见 C4。原始记录路径 `event_adapter.go:70` 的 `appendMessage` 按 `(session, role, content, turnID)` 存储、无去重，能满足「不与半截合并为同一条」且不污染模型重放上下文。配对历史里只有备用模型的完整答案。`appendMessage` 是 `stores` 包的私有方法，web 层调不到——需要给 `runner.HistoryStore` 增加一个「追加一条原始消息」的方法，由 `stores` 侧实现转发到既有 `appendMessage`（归属、轮次仍由服务端从上下文推导，不新增调用方自报归属的入口）。
- **降级发生后 `answer` 缓冲被截断，后续落库一律用截断后的值**：web 层在收到降级 / 失败事件时按携带的半截文本长度从 `answer` / `think` 尾部截断，此后配对历史（`handle_convo.go:344`）、轮次 `result`（`:340` 的 `finishTurn`）、corpus 日志（`:354`）用的都是不含半截的版本。已下发到前端的 SSE 报文不受影响（不回滚，R10）。由此产生的「实时视图 ≠ 历史视图 ≠ 幂等重放文本」差异记在 Risks。
- **频道侧降级通知只发简短提示**：频道的独立消息位置由平台决定（企微 WS 的 `Send` 是主动消息，会排在回复气泡之下；飞书 WS 的 `Send` 往 `chatID` 发消息、会掉出话题线程），且拿不到 R17 要求的全部六项事实。作者裁定只发简短提示，牺牲信息量换取实现简单与形态确定。

### 失败性质分类与决策表

`llm` 包导出的归一化类别与 `agent` 包的决策：

| 归一化类别 | 典型来源 | 重试 | 降级 | 打不可用标记 | 主模型冷却 | 类别码 |
|---|---|---|---|---|---|---|
| 额度耗尽 | 402；或任意状态码下的额度类错误码 | 否 | 立即 | 否（C3） | 长冷却 10 分钟 | `quota_exhausted` |
| 限流 | 429（含裸 429） | 否 | 立即 | 否 | 短冷却 60 秒 | `rate_limited` |
| 凭据无效 / 无权 | 401 / 403 | 是 | 重试耗尽后 | 是 | 短冷却 60 秒 | `auth_failed` |
| 模型不存在 | 404 | 是 | 重试耗尽后 | 是 | 短冷却 60 秒 | `model_not_found` |
| 请求格式错误 | 400 | 是 | 重试耗尽后 | 否 | **不设**（请求自身的问题） | `invalid_request` |
| 上下文超限 | 400 + `context_length_exceeded` 等 | 是 | 重试耗尽后 | 否 | **不设**（请求自身的问题） | `context_length_exceeded` |
| 服务端错误 | 5xx | 是 | 重试耗尽后 | 否 | 短冷却 60 秒 | `server_error` |
| 过载 | 503 / 529 | 是 | 重试耗尽后 | 否 | 短冷却 60 秒 | `overloaded` |
| 连接错误 / 超时 | 传输层 | 是 | 重试耗尽后 | 否 | 短冷却 60 秒 | `network_error` |
| 请求取消 | `context.Canceled` | 否 | 否 | 否 | 不改 | `canceled` |
| 未识别 | 其它 | 是 | 重试耗尽后 | 否 | 短冷却 60 秒 | `unknown` |

- 「重试」列的前提是**本次尝试尚未产出内容**；一旦已产出可见增量，后续失败一律不重试、直接换候选（C1）。该前提由 agent 层在调用点判定，决策表本身描述的是「未产出内容时」的行为。
- 「打不可用标记」为是的三类在进程存活期内不自动恢复（R23）；**该列只适用于备用候选**——主模型失败走冷却窗口，不打标（C8）。
- 「请求取消」单独摘出且优先于一切分类：客户端主动取消不是模型故障，重试与降级都会白烧配额。它是 R6「不存在不降级分支」的唯一例外（C7）。
- **主模型冷却只在「模型侧不可用」类失败上生效**：额度耗尽、限流、凭据无效、模型不存在、服务端错误、过载、连接错误。请求自身的错误（400 类的请求格式错误与上下文超限）**不触发冷却**——主模型本身是好的，只是这个请求它处理不了；给主模型设全局冷却会让一个超长 prompt 把主模型打入冷却、影响同一进程内的全部用户。
- **链路级失败码 `chain_exhausted`**：它不是上游错误的性质，因此不进上面的归一化类别枚举。两条链路级失败路径用它——候选链全部失败（链耗尽）、链耗尽短冷却期内新请求的快速失败。Web 的失败反馈 `error.code` 取该值，文案表为它单独准备一行（区别于「未识别」类的兜底文案：链耗尽是「所有候选都没成」，不是「不知道哪错了」）。

### 对外协议形状

Web SSE 新增两种消息，均为 `ChatMessage` 的可选嵌套字段，沿用 `toolResult` 的「嵌套对象 + 字段存在性判别」惯例：

- **降级 / 恢复通知**（`modelFallback`）：字段 `kind`（`switched` / `served_by_fallback` / `restored`）、`fromModel`、`fromProvider`、`toModel`、`toProvider`、`reason`（**类别码**，如 `quota_exhausted`，机器可读）、`message`（后端渲染的可读文案，与 `error.message` 查同一张表）、`cooldownSeconds`（剩余冷却秒数，仅前两种 kind 携带）。`served_by_fallback` 用于「冷却窗口内由备用服务、本次未发生切换」的情形（R17 的后半句）。
- **失败反馈**（`error`）：字段 `code`（归一化类别码；链路级失败取 `chain_exhausted`）、`message`（用户可读文案，由 `pkg/web/api` 的文案表按类别码查出）。失败时在结束消息之前单独下发一条，使前端可区分「模型报错」与「正常答完」（R20）。

两个字段都是 `ChatMessage` 的可选成员，SSE 与非流式响应体共用同一形状：Web 非流式（`postChat` 的非 SSE 分支）把本次请求收到的降级 / 恢复通知放进响应 JSON 的同一个字段，因此 R17 在非流式路径同样成立（`postChat` 末尾 `render.JSON(w, r, &cm)` 已有 `ChatMessage` 实例，加一个字段即可）。

**半截文本不出现在任何对外报文里**：agent 在降级 / 失败事件里携带的「本次尝试已产出的文本」只供消费方切分缓冲与写原始记录，web 层为该事件单独构造下发的 `ChatMessage`，不把这段文本序列化进 SSE 或响应体——用户已经收到过它（不回滚，R10），但协议里不再重复一遍。

频道侧不新增协议：降级与恢复以一条简短文本消息下发（形如「已切换至备用模型」），失败沿用既有的 `FinishStream(文案)` 通道，文案来源改为按类别码查 `pkg/web/api` 的文案表。

---

## High-Level Technical Design

> *以下为方向性示意，用于评审时确认时序与形状，不是实现规范。实现者应把它当作上下文，而不是照抄的代码。*

单次请求内的降级时序（流式路径；非流式路径同构，只是没有增量产出、通知走回调）：

```mermaid
sequenceDiagram
    participant API as handleSSEStream
    participant AL as AgentLoop
    participant CH as ModelChain（进程级）
    participant LLM as 候选 client

    AL->>CH: Acquire（本次用哪个候选）
    CH-->>AL: 主模型 + epoch + 本次非主服务=false
    AL->>LLM: StreamChat(主模型, 历史)
    LLM-->>API: delta …（已产出内容）
    LLM-->>AL: error 429
    AL->>AL: 分类 → 限流 → 已产出内容 → 不重试
    AL->>CH: Report(主模型, 限流, epoch)
    CH-->>AL: 下一候选 = 备用一
    AL->>API: 降级通知事件（before 备用回答）
    AL->>LLM: StreamChat(备用一, 同一份历史)
    LLM-->>API: delta …（备用模型的完整答案）
```

进程级状态与请求级状态的分层：

```mermaid
stateDiagram-v2
    [*] --> 主模型
    主模型 --> 备用N: 主模型失败且可降级<br/>（主模型进入冷却窗口）
    备用N --> 备用N+1: 当前候选失败
    备用N --> 主模型: 冷却到期且主模型成功<br/>（清冷却，发出恢复通知）
    备用N --> [*]: 链耗尽（置短冷却，请求失败）
```

- **进程级（持锁）**：主模型冷却截止时间、当前降级候选指针、已标记不可用的候选集合、链耗尽短冷却截止时间、epoch。
- **请求级（不持锁）**：当前候选序号、本候选已重试次数、本次模型调用内累计的上游调用数。

---

## Implementation Units

### Flow 追溯

| Flow | 单元链路 | 验收示例 |
|---|---|---|
| F1 降级 | U1 → U2 → U3 → U4 → U5/U6 | AE1, AE2, AE3, AE5, AE8, AE9, AE10 |
| F2 回切 | U3 → U4 → U5/U6 | AE4 |
| F3 链耗尽 | U3 → U4 → U5/U6 | AE6 |
| 流程外：未配置候选（只退避重试，不切换） | U2 → U4 → U7 | AE7 |
| 流程外：进程重启回到主模型 | U3 → U7 | AE11 |

### U1. 结构化上游错误与失败性质分类

**Goal:** 让上游失败以可程序化判定的方式携带状态码与 provider 结构化错误码，并归一化为少数几个失败类别；错误对象不携带响应体原文。

**Requirements:** R5, R6, R23

**Origin flows:** F1（前置：失败性质判定）— 本单元只提供判定输入，不独立成流程

**Dependencies:** None

**Files:**
- Create: `pkg/services/llm/errors.go`
- Create: `pkg/services/llm/errors_test.go`
- Modify: `pkg/services/llm/openai.go`
- Modify: `pkg/services/llm/anthropic.go`

**Approach:**
- 新增一个上游错误类型，携带：provider 名、HTTP 状态码、provider 原始错误码（`error.code`）、provider 错误类型（`error.type`）、归一化类别、可选的 `Retry-After` 时长、底层错误（供 `Unwrap`）。`Error()` 文本只含上述结构化字段，不含响应体。
- 归一化类别是一个枚举，取值与决策表一致：`quota_exhausted` / `rate_limited` / `auth_failed` / `model_not_found` / `invalid_request` / `context_length_exceeded` / `server_error` / `overloaded` / `network_error` / `canceled` / `unknown`。
- **provider 错误码表就近放在各 provider 文件**：OpenAI 的码（`insufficient_quota` / `credit_balance_exhausted` / `organization_spend_limit_exceeded` / `project_spend_limit_exceeded` / `api_key_spend_limit_exceeded` / `organization_usage_limit_exceeded`）与 OpenRouter 的 `error.metadata.error_type`（`payment_required` / `rate_limit_exceeded` / `context_length_exceeded` / `provider_overloaded` 等）放在 `openai.go`；Anthropic 的码（`billing_error` / `enforced_spend_limit_reached` / `contract_spend_limit_reached` / `linked_organization_spend_limit_reached`）与其文本兜底（`credit balance is too low`）放在 `anthropic.go`。`errors.go` 只留类型、类别枚举与通用状态码兜底。
- 判定顺序：额度类码表 → 限流类码表 → 状态码（429 与 402 直接归位，**裸 429 归限流类**）→ 上游 message 文本兜底（仅 Anthropic 需要）。
- provider 方言解析各归其位：OpenAI 方言（同时服务 openai / openrouter / ollama）解析 `error.code` 与 `error.type`；OpenRouter 额外优先取 `error.metadata.error_type`；Anthropic 解析 `error.type` 与 `error.details.error_code`；Ollama 的 `error` 是字符串形态，只能取状态码。
- 四个错误拍平点（openai `:213` / `:449`，anthropic `:97` / `:203`）改为构造该错误类型。流式两处把 body 读取上限从 1024 字节提高，确保错误码字段落在截断窗口内。
- **错误路径不再转储完整请求体**：既有实现在流式失败时把整个请求体（含全部会话历史与工具定义）打到 stdout（`openai.go:210` 的 `fmt.Fprintf(os.Stderr, ...)`、anthropic `:196-198`），并写进结构化日志（`"reqBody", string(reqBodyBytes)`）。本特性把单次模型调用的上游尝试放大到最多 `3 × 链长`，每次失败都可能再转储一次全量请求体。改为只记状态码与请求体字节数。响应体（`respBody`）留在日志侧没问题，**请求体不留**。
- **传输层错误不暴露端点地址**：`http.Client.Do` 返回的 `*url.Error` 文本含完整的上游 URL（可能是内网地址），它会经 `%w` 包装链进入 `apiFail` 的 HTTP 响应体（`pkg/web/api/api.go:255`）与轮次 `result` 落库（`pkg/web/api/handle_turn.go:110`）。结构化错误只保留错误原因（`url.Error.Err` 的文本），不保留 URL；`Error()` 的输出只含 provider、状态码、错误码与归一化类别。
- **补上「上游以 200 返回错误」这条被吞掉的路径**（否则降级能力在真实网关上等于不存在）：
  - OpenAI 方言：`parseStreamResponse`（`openai.go:237`）对 `choices` 为空的分片直接 `continue`（`:304-307`），OpenRouter 以 200 + `{"error":{...}}` 返回错误时，分片既没有 choices 也没有内容，解析器一路跳到流尾、推一个空的 `Done` 事件——**没有错误、没有内容**。改为：`choices` 为空但分片里带 `error` 对象时，按同一个结构化错误构造并终止流。
  - Anthropic 方言：`handleStreamEvent`（`anthropic.go:346`）的 `default` 分支只记日志（`:474`），SSE 的 `error` 事件（`{"type":"error","error":{...}}`）被当成未知事件忽略，同样得到空答案。改为：识别 `type == "error"` 并终止流。
  - 两条路径产出的错误与非流式的错误同类型，同一套分类规则适用。
- `Retry-After` 从响应头解析（秒数或 HTTP-date 两种形态），解析结果随错误携带；解析不出时留空。
- 传输层错误（连接失败 / 超时）与 `context.Canceled` 各自归类，不并入 HTTP 错误路径。
- 供应商名对外取配置里的 `Type`（用户视角，如 `openrouter`），方言是内部概念不外露。

**Patterns to follow:**
- `pkg/services/llm/client.go:12` 的 sentinel 错误写法（`errors.New` + `errors.Is` 判定）
- `pkg/services/llm/openai_test.go:61` 的 `httptest.NewServer` 假上游写法
- `pkg/services/llm/openai_test.go:352` 现有的错误路径测试位置（扩写而非另起炉灶）

**Test scenarios:**
- OpenAI 429 + `{"error":{"type":"insufficient_quota","code":"credit_balance_exhausted"}}` → 状态码 429、错误码 `credit_balance_exhausted`、类别为额度耗尽。
- OpenAI 429 + `{"error":{"type":"rate_limit_error","code":"slow_down"}}` → 类别为限流，**不是**额度耗尽（两者必须可区分）。
- OpenAI 429 **无错误体**（网关场景）→ 类别为限流，不落进「未识别」。
- OpenAI 401 + `code=invalid_api_key` → 凭据无效类；OpenAI 404 + `not_found_error`/`model_not_found` → 模型不存在类。
- OpenAI 400 + `code=context_length_exceeded` → 上下文超限类，与普通 400（请求格式错误类）区分开。
- Anthropic 402 + `{"error":{"type":"billing_error"}}` → 额度耗尽类；Anthropic 429 + `error.type=rate_limit_error` 且 `details.error_code=ramp_limit_exceeded` → 限流类。
- Anthropic 400 + `invalid_request_error` 且 message 含 `credit balance is too low` → 额度耗尽类（文本兜底路径）。
- Anthropic 529 + `overloaded_error` → 过载类；Anthropic 500 + `api_error` → 服务端错误类。
- OpenRouter 402 + `error.metadata.error_type=payment_required` → 额度耗尽类。
- **上游以 200 返回错误**：OpenRouter 流式返回 200 + `data: {"error":{"code":"...","metadata":{"error_type":"payment_required"}}}` → 流必须以错误结束，类别为额度耗尽，**不能**是「无错误的空流」（当前实现会 `continue` 掉这个分片后推一个空 `Done`，断言这条能测出该缺口）。
- Anthropic 流式返回 `event: error` + `data: {"type":"error","error":{"type":"overloaded_error"}}` → 流以错误结束，类别为过载。
- Ollama 404 + `{"error":"model not found"}` → 模型不存在类（仅状态码可依据）。
- 响应 429 且带 `Retry-After: 3` → 错误上带 3 秒；带 HTTP-date 形态 → 换算为剩余时长；无该头 → 时长为空。
- 错误对象的文本输出**不含**响应体原文：上游 body 里放入形如 `sk-abc123secret` 的片段时，断言错误文本与 `Error()` 中都不出现该片段。
- 传输层连接被拒 → 归连接错误类；`context.Canceled` → 归请求取消类。
- **错误路径不转储请求体**：上游返回 400 时，断言错误日志与 stdout 里不出现请求体内容（用一段独特的会话文本做探针）。
- **传输层错误不暴露端点**：把备用候选的 URL 设成一个可识别的内网地址、让它连接失败 → 断言错误的 `Error()` 文本里不含该地址（只含错误原因）。
- 归一化类别的取值集合与决策表的「类别码」列逐一对应（断言枚举无遗漏、无多余）。

**Verification:** `go test ./pkg/services/llm/...` 全绿；能用 `errors.As` 从任意被 `%w` 包装过的错误里取出该错误类型与归一化类别。

---

### U2. 候选链配置与备用 client 构造

**Goal:** 提供编号槽位的候选链配置、槽位有效性判定、备用 client 的构造与失败降级，以及退避与冷却参数。

**Requirements:** R1, R2, R4, R7, R14

**Origin flows:** F1（前置：候选链配置与构造）

**Dependencies:** None

**Files:**
- Modify: `pkg/settings/config.go`
- Modify: `pkg/settings/config_test.go`
- Modify: `pkg/services/stores/llm.go`

**Approach:**
- 在 `settings` 包新增一个独立的槽位类型，字段语义与 `Provider` 一致（模型名、URL、APIKey、供应商类型、温度、超时，外加 `Debug` 与 `LogDir`——R4 要求「同一组字段语义」，少了这两个，备用候选就没法开调试输出、也没法写交互日志），但**不带 `required` 标记**。
- **槽位类型的内层字段不写 `envconfig` tag**，由外层字段的 tag 提供编号前缀：`Config` 上放固定数量的具名槽位字段（数量为一个编译期常量，取 3 级备用），每个的 tag 是 `FALLBACK_<N>`。内层键名由字段名派生，因此环境变量名是 `MORIGN_FALLBACK_<N>_MODEL` / `_URL` / `_APIKEY` / `_TYPE`。内层无 tag 也意味着 `envconfig` 的裸名回退不会触发（`envconfig v1.4.0` 的 `Alt` 取自 `envconfig` tag 的值，无 tag 即为空），各槽位互不串扰。注意 `APIKEY` 与主模型的 `API_KEY` 拼写不同，`.env.example` 需写明。
- **槽位字段声明在 `Config` 里所有 `Provider` 字段之前**：envconfig 的 `Process` 按字段声明顺序遍历，遇到第一个缺失的 `required` 字段即 `return`（`envconfig.go:207-212`），其后的字段永不被赋值。`Embedding Provider`（`config.go:89`）的 `Model` 带 `required:"true"`，若 `MORIGN_EMBEDDING_MODEL` 未设且环境里也没有裸 `MODEL`（裸名回退，`envconfig.go:194-196`），`Process` 在这里提前返回。槽位若声明在其后，这类部署的候选链会被静默清零——「缺槽即未配置而非加载失败」的口径要求槽位不受这条提前返回影响，因此前置声明。
- 槽位「已配置」的判定：模型名非空且（URL 或 APIKey 至少一个非空）。半配置槽位视为未配置。
- 提供一个从配置取候选链的方法：按编号从 1 起取**已配置的前缀**——某一级未配置完整，则该级及其后的槽位一律不生效；无备用候选等价于未配置候选。（这是 C6 的裁定：配置期缺槽按前缀截断，不在运行时逐级跳过。）
- 新增退避与冷却参数：每候选重试次数（默认 2）、退避基数毫秒（默认 500）、退避倍数（默认 2）、单次退避上限毫秒（默认 5000）、主模型短冷却秒（默认 60）、额度耗尽长冷却秒（默认 600）、链耗尽短冷却秒（默认 5）。
- `stores` 包新增一条备用 client 构造路径：输入槽位，输出 `llm.Client`。构造失败（不支持的 provider 等）返回错误由调用方处理，**不得 `os.Exit`**——与主模型 `initLLMClient` 的行为区分开。

**Patterns to follow:**
- `pkg/settings/config.go:102` 的 `Provider` 结构体形状与 envconfig 命名风格
- `pkg/settings/config_test.go:11` 的 `processConfig` helper（`t.Setenv` 造 `MORIGN_*` 后 `envconfig.Process` 到独立 `*Config`）
- `pkg/services/stores/llm.go:73` 的 `NewLLMClient` 到 `llm.Option` 的映射

**Test scenarios:**
- 只配 `MORIGN_FALLBACK_1_*`（模型名 + URL + APIKey 三者齐备）→ 候选链长度为 1，候选内容与配置一致。
- 配 1、2、3 三级 → 候选链长度为 3，顺序与编号一致。
- 只配第 2 级、第 1 级留空 → 无备用候选（编号必须从 1 连续，前缀截断）。
- 第 1 级只配 `MORIGN_FALLBACK_1_MODEL` 而不配 URL 与 APIKey → 第 1 级视为未配置，第 2 级即便配全也不生效，无备用候选。
- 环境里存在裸 `MODEL` / `API_KEY` 变量时，备用槽位不被裸名污染——候选链长度只由 `MORIGN_FALLBACK_<N>_*` 决定，三个槽位不会读到同一个裸值。
- 备用槽位类型不带必填校验：`MORIGN_FALLBACK_1_*` 全部缺失时，`envconfig.Process` 不返回错误，主模型相关的配置仍被正常赋值。
- **槽位不受 envconfig 提前返回影响**：不设 `MORIGN_EMBEDDING_MODEL`、也不设裸 `MODEL`（触发 `Process` 在第一个 `required` 字段处提前返回）时，只设 `MORIGN_FALLBACK_1_*` → 槽位字段仍被正确赋值（断言这条能测出「槽位声明在 Provider 之后」的实现）。
- 退避与冷却参数取默认值：未设环境变量时，每候选重试 2 次、退避基数 500ms、短冷却 60s、额度长冷却 600s、链耗尽短冷却 5s。
- 备用 client 构造：槽位类型为不支持的 provider（如 gemini）→ 构造返回错误而非退出进程。

**Verification:** `go test ./pkg/settings/...` 全绿；候选链取值方法在无配置时返回空链且不产生任何副作用。

---

### U3. 进程级候选链状态持有者与失败决策

**Goal:** 提供进程级的共享状态（冷却窗口、当前降级候选、不可用标记、epoch）与失败决策表，把一次失败映射成「重试 / 换候选 / 终止」。

**Requirements:** R6, R11, R12, R13, R14, R15, R16, R22, R23

**Origin flows:** F1、F2、F3（决策与进程级状态）— F1 的换候选决策、F2 的冷却到期与回主模型、F3 的链耗尽与短冷却

**Dependencies:** U1, U2

**Files:**
- Create: `pkg/services/agent/model_chain.go`
- Create: `pkg/services/agent/model_chain_test.go`

**Approach:**
- 在 `agent` 包新增一个进程级的候选链状态持有者，构造时接收有序候选列表（候选 = `llm.Client` + 模型名 + 供应商名）与重试/冷却参数。
- **状态分两层**：
  - 进程级（持锁）：主模型冷却截止时间、当前降级候选指针、已标记不可用的候选集合、链耗尽短冷却截止时间、单调递增的 epoch。
  - 请求级（不持锁）：当前候选序号、本候选已重试次数、**本次模型调用内**累计的上游调用数——放在 AgentLoop 每次 `Run` 的局部状态里，由调用方持有。
- **不用「链游标」这个进程级单值**：并发下无法定义「当前候选是谁」。共享状态只回答一个问题——「冷却窗口内新来的请求用哪个候选」，取「**当前降级候选指针**（最近一次实际服务的候选），跳过其中已打不可用标记的候选；指针为空时取候选列表里第一个未被标记不可用的非主候选」。
- 提供三个入口方法：
  - `Acquire`（本次请求该用哪个候选）：在同一临界区内读冷却截止时间、读不可用集合、选候选、判定「本次是否由非主候选服务」，返回候选、epoch 与该判定。冷却窗口生效时用当前降级候选；否则用主模型。链耗尽短冷却生效时直接返回快速失败。**链长为 1（无备用候选）时恒用主模型**：没有候选可承接，冷却窗口与链耗尽短冷却都不置位（C11）。
  - `ReportFailure`（上报一次失败）：输入候选、类别与 epoch，输出下一步动作——重试同一候选 / 取下一候选 / 终止。决策表见「失败性质分类与决策表」。**只有主模型自身的失败才设置主模型冷却**（且仅限模型侧不可用的失败类别，C9）；备用候选失败只更新该候选的不可用标记。epoch 落后于当前值的失败上报**只更新不可用标记，不改冷却与降级候选指针**。
  - `ReportSuccess`（上报一次成功）：若成功的是主模型且此前处于降级状态，原子地清冷却并返回恢复上下文。**成功上报不受 epoch 保护**——主模型成功是单调改善信号，滞后的成功也允许清冷却（否则并发下主模型明明已恢复却要再等一个冷却窗口，SC2 失效）。恢复通知的幂等由「冷却是否处于置位状态」保证：已清则不再发第二条。
- **epoch 的递增点只有一处**：主模型冷却窗口被置位时 +1。其余状态变化（打标、指针前移、短冷却置位）不动 epoch——epoch 的用途只有一个：识别「过期的失败上报」，避免它推翻更新的恢复状态。
- 打标语义：凭据无效、无权、模型不存在三类把该候选标记为不可用，在进程存活期内不自动恢复（R23）。额度耗尽**不**打标（C3），走长冷却。**打标只适用于备用候选**——主模型失败一律走冷却窗口，不进不可用集合（C8）：主模型一旦被打标就在进程存活期内永久不可用，R13 的自动回切会彻底失效。
- 链耗尽时置进程级短冷却并终止。短冷却**只影响新请求进入时的候选选择**，不终止在途请求；在途请求按自身剩余候选继续尝试。**链长为 1 时不置短冷却**（C11）；400 类（请求自身的问题）与取消不置短冷却。
- 锁只覆盖状态读写，不覆盖退避等待与上游调用。
- **状态变化打结构化日志**：发生降级、恢复、链耗尽、候选被标记不可用时各记一条（`logger().Info` / `logger().Warn`），字段含候选序号、模型名、供应商名、归一化类别码、epoch、剩余冷却秒数。这是运维者在进程内唯一能回答「现在在用哪个模型、为什么降的、什么时候会回切」的抓手（origin 的 A1 运维者）。
- 时间源可注入（默认 `time.Now`），使冷却到期可被测试推进。

**Patterns to follow:**
- `pkg/services/agent/tool_executor.go:88` 的取消优先处理惯例（取消整批丢弃，不伪装成失败）
- `pkg/services/agent/agent_loop_test.go:15` 起的 mock 风格（本单元不依赖 mock client，只测纯状态与决策）

**Test scenarios:**
- 决策表逐项：额度耗尽 → 立即换候选、不打标、置长冷却；限流 → 立即换候选、不打标；凭据无效 → 先重试同一候选、重试耗尽后换候选并打标；服务端错误 → 重试同一候选、重试耗尽后换候选且不打标；请求取消 → 直接终止且不换候选、不打标。
- 「请求取消」优先级：传入被 `%w` 包装的取消错误时，分类为取消而非服务端错误。
- 打标语义：凭据无效（401/403）与模型不存在（404）打标；限流、额度耗尽、服务端错误、上下文超限均不打标（C3）。
- **主模型不打标**：主模型返回 401 → 置短冷却并降级，但主模型**不**进不可用集合；冷却到期后的下一个请求仍会再试主模型（断言这条能测出「主模型被打标后永久跳过」的实现，C8）。
- 冷却窗口：切换到备用后主模型进入冷却；冷却窗口内 `Acquire` → 返回备用候选，且「本次由非主候选服务」为真。
- 冷却到期：把时间推进到冷却截止之后 → `Acquire` 返回主模型；主模型成功 → 返回恢复上下文且冷却被清；主模型失败 → 重新进入降级流程并延长冷却。
- 冷却时长的两种：额度耗尽触发的是 10 分钟长冷却，普通失败触发的是 60 秒短冷却；推进 59s → 仍用备用，推进 61s → 回主模型；额度场景推进 599s → 仍用备用，推进 601s → 回主模型。
- **400 类失败不触发主模型冷却**（C9）：主模型返回 `context_length_exceeded` 并降级 → 断言主模型没有进入冷却窗口，下一个请求仍然先试主模型。
- 跳过不可用候选：某候选已被标记不可用时，取下一候选（AE5 的运行时读法）。
- 链耗尽：全部候选失败 → 返回终止动作并置短冷却；短冷却生效期间新请求 → 直接快速失败，不重走整条链；在途请求不受短冷却影响，继续按自身剩余候选尝试。
- **链长为 1 时不置任何冷却**（C11）：只有主模型的部署里，主模型失败 → 降级（实际是终止）→ 断言没有置主模型冷却、也没有置链耗尽短冷却；下一个请求仍然先试主模型。
- **冷却期内的候选起点是指针**：链为 [主, 备用一(持续 5xx), 备用二(健康)]，第一次请求降级到备用一后备用一又失败 → 指针前移到备用二；此后冷却窗口内的新请求直接取备用二（不再先试备用一）。
- **epoch 只在冷却置位时递增**：打标、指针前移不改变 epoch。
- **滞后的成功上报仍然生效**：请求 A 让主模型失败并置冷却（epoch 递增），请求 B 此前已在途且主模型成功 → B 的成功上报清冷却并产出恢复上下文（不受 epoch 保护）。
- epoch 保护：请求 A 持有 epoch N 并在备用候选上失败；请求 B 持有 epoch N+1 且已让主模型恢复；此时 A 的迟到失败上报**不**改冷却窗口与降级候选指针（主模型保持已恢复状态）。
- 新建持有者的初始态：冷却截止时间为零、降级候选指针为空、不可用集合为空、epoch 为零；首个 `Acquire` 返回主模型且「本次由非主候选服务」为假（AE11 / R16）。
- 不可用标记无过期：候选被标记不可用后，把时间推进超过冷却窗口 → 仍被跳过（R23）。
- **状态变化有日志**：降级、恢复、链耗尽、候选被打标四类事件各产生一条含类别码与候选标识的日志。
- 并发：多个 goroutine 并发调用上述入口，断言无数据竞争（测试带 `-race` 运行）且状态收敛。

**Verification:** `go test -race ./pkg/services/agent/...` 全绿；决策表与「失败性质分类与决策表」逐行对应。

---

### U4. AgentLoop 接入降级编排

**Goal:** 在 AgentLoop 的两个模型调用点接入候选选择、重试、切换与通知产出，覆盖流式与非流式两条路径。

**Requirements:** R6, R7, R8, R9, R10, R11, R12, R13, R17, R18, R19, R22

**Origin flows:** F1、F2、F3（编排主路径）— 三个流程的调用顺序、事件产出与历史重放均在此单元

**Dependencies:** U3

**Files:**
- Modify: `pkg/services/agent/agent_loop.go`
- Modify: `pkg/services/llm/event.go`
- Modify: `pkg/services/agent/agent_loop_test.go`

**Approach:**
- `AgentLoopConfig` 增加一个可选的候选链持有者字段。为 nil 时行为与改造前完全一致——这保证 CLI（`main.go`）与既有单测零改动。
- **持有者非 nil 时以持有者的候选 0 为准**，`AgentLoopConfig.LLM` 被忽略（该字段仅为 CLI 与单测的 nil 路径保留），避免主模型出现两份引用。
- 流式路径改造为两层：外层按候选链选候选并消费该候选的事件流，内层在流上出错时按 U3 的决策走「重试同一候选」或「换下一候选」。换候选时用**本轮开始时的** `messages` 重放——`messages` 在工具轮之间才会追加，本轮失败时尚未追加本轮的半截 assistant 文本，R9 天然成立。
- **候选的推进是请求级的、跨工具轮保留**：一次降级之后，本请求后续的工具轮继续用**当前候选**（备用模型），不回退到主模型；工具轮成功不重置候选序号，重试计数与调用预算同理。这样「当前候选」是请求内唯一的一份状态，与 U3 的进程级冷却状态不冲突。
- **「已产出内容」的判定归本单元**：U3 的决策表描述的是「未产出内容时」的行为；一旦本次尝试产出过 `Delta` 或 `Think`，后续失败一律不重试同一候选、直接换候选（C1）。该判定在本单元的调用点完成，U3 的 `ReportFailure` 因此不需要接收这个入参——「换下一候选」的动作由本单元决定，「重试还是终止」由 U3 的类别决定。
- **失败事件携带本次尝试已产出的文本**：agent 在每次尝试期间累积本尝试的 `Delta` 与 `Think`（`agent_loop.go:73-87` 本来就逐条看到这些事件），失败时把两者放进降级 / 失败事件的附加字段。消费方按这个长度从自己缓冲的尾部截断（见「半截文本由失败事件携带，缓冲切分由消费方持有」）。agent 不持有 `answer`，也不需要知道下游怎么缓冲。
- 降级与恢复以独立的通知事件产出，事件自包含全部上下文字段（类别码、模型与供应商、冷却剩余时间），`Done=false` 且不含增量内容。降级通知在切换瞬间、备用候选开始产出**之前**产出（R19）。
- **通知事件的 `Author` 取一个非 assistant 的固定值**，并且**跳过判定收敛在持久化适配层一处**——`llm.Event` 同时是持久化载体，误传会写进一条空 assistant 历史并触发 `AddHistory` 的同 User 去重；而落库入口不止一处（Web 流式、Web 非流式的 `OnToolResult`、频道侧的持久化调用），靠各调用点自觉跳过必有一处漏。做法是给事件加一个显式的「这是通知事件」标记（而不是靠 `Author` 字符串约定），由 `stores` 的 `historyAdapter.AppendEvent` 在入口统一拦截并直接返回——调用点默认安全，不依赖每个 handler 都记得判断。
- 非流式路径同构改造：失败的 `Chat` 调用按同一决策表重试或换候选，重放同一份 `messages`。**非流式没有事件通道**（`RunNonStreaming` 返回 `(string, error)`），因此降级与恢复通知走一个与既有 `OnToolResult` 同形的回调——本单元只定义回调的形状与触发时机，**挂载由 U7 完成**（Web 侧 `handle_convo.go:142` 的 `AgentLoopConfig`、频道侧 `handle_platform.go:212` 与 `:311`）。
- 切换成功后重试计数归零（R11，请求级状态）；跨全链的调用计数喂给 R22 的预算闸门——闸门按**本次模型调用**计数，不跨 agent 轮次累计（C10）：`MaxLoop` 默认 12，一个带 4 轮工具调用的正常对话就有 4 次上游调用，按整请求计数会把正常对话判成预算耗尽。
- **跨方言切换前清洗 thinking**：目标候选与失败候选不是同一家供应商时，重放前清空历史中 assistant 消息的 `Thinking` 字段（见「跨方言切换前清洗历史里的 thinking 块」）——thinking 块在 Anthropic 需要签名、在 OpenAI 兼容端不被识别，原样重放会让第一个备用候选首个请求就 400。
- 冷却窗口内由备用候选服务的请求，即使本次没有发生切换，也要产出一次降级通知（R17，kind 为 `served_by_fallback`）。

**Patterns to follow:**
- `pkg/services/agent/agent_loop.go:73` 的事件消费结构与 `:95` 的工具执行后回填 `messages` 的写法
- `pkg/services/agent/stream.go:31` 对 `event.Done` 的判定方式（新增事件必须 `Done=false`，不得被误判为结束）
- `pkg/services/agent/agent_loop.go:30` 的 `OnToolResult` 回调形状（非流式侧信息走回调的既有惯例）
- `pkg/services/agent/agent_loop_test.go:198` 的 `multiSeqMock`（每轮不同序列）用于编排测试

**Test scenarios:**
- 主模型返回 402 → 立即切换到**第一**备用候选（断言不是第二备用）、不做重试、产出降级通知事件且其类别码为额度耗尽，备用产出完整答案（AE1）。
- 主模型返回 429 且流式已产出部分 delta → 同一候选**没有第二次调用**（不重试），直接切到下一候选；断言切换发生在**下一次** `StreamChat` 调用上而非流中途（R8）；断言用户侧已收到的半截 delta 仍在已下发的报文中（R10、AE2）。
- 主模型返回 503 → 退避后对**同一候选**重试；仍失败才换下一候选（AE9）。断言调用次数与候选顺序。
- 主模型返回 400 → 重试至上限后换下一候选；链全部耗尽才作为失败上报（AE8）。
- **C1 的判别力**：流式已产出部分内容后收到 503（C1 前后行为不同的类别）→ 断言同一候选没有第二次调用。若用 429 测这条断言会恒真、测不出 C1。
- 对话中已有两轮工具调用与工具结果时发生降级 → 备用候选收到的历史包含这两轮工具调用与结果（AE3）。
- 降级已发生且新候选再次失败 → 主模型被调用 3 次后切换，备用候选被**独立**调用 3 次（1 次初始 + 2 次重试）后才判失败，证明重试计数未沿用（R11、AE10）。
- **降级后跨工具轮继续用当前候选**：降级到备用一、工具轮执行完毕后再发起下一轮 → 断言第二轮用的是备用一，主模型没有被调用（请求级候选不回退）。
- 通知事件顺序：降级通知事件产出在备用候选的首个增量事件**之前**（R19）。
- 冷却窗口内发起的请求：直接用备用候选服务，且仍产出一次降级通知（kind 为 `served_by_fallback`）；主模型在此期间没有收到调用（R17）。
- 冷却窗口到期后的请求：先调用主模型；主模型成功 → 产出恢复通知事件；主模型失败 → 重新降级并延长冷却（R13、AE4）。
- **失败事件携带的半截文本只含本次尝试的产出**：agent 第 1 轮产出正常文本、第 2 轮降级 → 断言降级事件里携带的半截文本**只**是第 2 轮那次尝试产出的部分，不含第 1 轮的文本（agent 侧按尝试逐次累积，缓冲截断由 U5 做）。
- 候选链耗尽 → 产出错误事件；错误事件携带最后那次尝试已产出的半截文本（若最后一次尝试产出过内容），本次请求**不**再产出任何新的增量内容（R15 配合 R20 的失败反馈由 U5 承担）。
- 跨链累计调用触顶 → 请求以失败结束，不再调用下一级候选（R22）。
- **多轮工具调用不被预算闸门误伤**（C10）：一次带 4 轮工具调用的请求（链长为 1）正常走完 4 轮成功，不被判预算耗尽。
- **跨方言切换清洗 thinking**：主模型是 OpenAI 形态、备用候选是 Anthropic 时，备用候选收到的历史里 assistant 消息的 thinking 已被清空（断言收到的历史不含 thinking 内容），而工具调用与工具结果仍在（AE3）。
- 通知事件不进持久化：断言降级通知事件不产生历史条目、不触发 `AddHistory` 的同 User 去重；拦截点在持久化适配层入口（断言 `AppendEvent` 收到通知事件时不写任何记录）。
- 非流式路径：402 立即切换、503 重试后切换、链耗尽失败三个场景；且非流式的降级通知通过回调送达（断言回调被调用并携带类别码与模型标识）。
- 未配置候选链（持有者为 nil）时：失败行为与改造前一致——不重试、直接失败、不产通知。
- 持有者非 nil 但无备用候选时：最多 2 次退避重试后上报失败，不切换、不产降级通知（与 nil 的语义不同，AE7）。

**Verification:** `go test ./pkg/services/agent/...` 全绿；候选链持有者为 nil 时，改造前既有用例全部保持通过。

---

### U5. Web SSE 的降级通知与失败反馈

**Goal:** 把降级 / 恢复通知与最终失败反馈下发到 Web 前端，并保证半截文本不进配对历史但进原始记录。

**Requirements:** R10, R17, R18, R19, R20

**Origin flows:** F1、F2、F3（Web 侧可见性）— 降级/恢复通知与最终失败反馈

**Dependencies:** U1, U4

**Files:**
- Modify: `pkg/web/api/convo_basic.go`
- Modify: `pkg/web/api/handle_convo.go`
- Modify: `pkg/web/api/handle_platform.go`
- Modify: `pkg/web/api/handle_convo_test.go`
- Modify: `pkg/services/runner/runner.go`
- Modify: `pkg/services/stores/event_adapter.go`
- Modify: `docs/swagger.json`
- Modify: `docs/swagger.yaml`

**Approach:**
- `ChatMessage` 增加两个可选的嵌套字段：降级 / 恢复通知对象与失败反馈对象，字段名与形状见「对外协议形状」。沿用 `toolResult` 的嵌套对象惯例，前端按字段存在性分流。
- **用户可见文案统一由 `pkg/web/api` 一处持有**：一张「类别码 → 文案」表，Web SSE 的 `error.message`、Web 非流式失败的响应文案、频道的 `FinishStream` 文案、降级通知的 `message` 全部查它。表里除归一化类别码外，**链路级失败码 `chain_exhausted` 也要有一行**——链耗尽与「未识别」对用户是两回事。agent 事件里带的是类别码而非成品文案，避免 agent 与 web 各养一张文案表而漂移。降级通知的 `reason` 是**类别码**（机器可读，供前端分流），`message` 是后端按同一张表渲染的**可读文案**——两者并存，前端不必自己维护一份措辞映射。
- `handleSSEStream` 在事件循环里识别通知事件：写出一条带通知字段的 SSE 消息（`chunkIdx` 照常递增，`id` 惯例不变），不累加进 `answer`。
- **半截文本的处置**：web 层是 `answer` / `think` 缓冲的持有者，因此切分也在这里做——收到降级 / 失败事件时，按事件里携带的「本次尝试已产出的文本」长度，从 `answer` / `think` 的**尾部**截断（失败尝试一定是最后一次产出，尾部截断即精确切分；`handle_convo.go:288` 的 `answer` 跨工具轮累积，直接清空会连带丢掉前几轮已成功的文本）。截断后：
  - 被截掉的那段半截文本**写入原始记录**（`convo.Message`，无去重），不进配对历史——配对历史里只有备用模型的完整答案，且该 user prompt 对应且仅对应一条 assistant 消息（C4、R10）。
  - 已下发到前端的报文不回滚（R10），用户看到的仍是「半截 + 完整」。
  - 后续落库（配对历史 `:344`、轮次 `result` `:340`、corpus 日志 `:354`）一律用截断后的 `answer`。
- **原始记录的写入入口要新开一个**：既有 `appendMessage`（`event_adapter.go:70`）是 `stores` 包的私有方法，web 层调不到；走 `rnr.Persist` 也不对——那会按 `Author` 分支再建一条配对的 assistant 消息，正好违反 C4。做法是给 `runner.HistoryStore` 增加一个「追加一条原始消息」的方法（如 `AppendRawMessage(ctx, sessionID, role, content)`），由 `stores` 侧实现转发到既有 `appendMessage`（归属与轮次仍由服务端从上下文推导，不新增调用方自报归属的入口），`Runner` 上加同名透传。
- 失败反馈：现有代码在收到错误时 `break` 后仍照常写结束消息与 `[DONE]`，前端无法区分失败与正常结束。改为在结束消息之前先写一条带失败字段的消息，结束消息与 `[DONE]` 保持既有形态不变（R20）。
- **非流式路径（`postChat` 的非 SSE 分支）同样下发降级通知**：降级通知经 U4 的回调送达（挂载见 U7），`postChat` 把收到的通知放进响应 JSON 的 `ChatMessage` 可选字段——R17 的「必须发出」在非流式路径同样成立，响应体就是它的下发通道。
- **非流式的失败文案也查同一张表**：`apiFail` 把 `err.Error()` 原样放进响应体的 `message` 字段（`pkg/web/api/api.go:255`），那是 Web 非流式的第四个用户可见出口。不直接透传错误串——按归一化类别码查文案表得到可读文案，`code` 仍带类别码，让 Web 流式、Web 非流式、频道三条出口对同一类失败说同一句话。
- 频道侧的 `translateLLMErrorToUser` 改为按类别码查文案表，替换现有的字符串匹配——它当前看不见 429 与 402，且字符串匹配正是本特性要根除的判定方式（R5）。
- 重新生成接口文档（`make gen-apidoc`），让新增字段进入对外契约。

**Patterns to follow:**
- `pkg/web/api/handle_convo.go:269` 的工具结果事件分支（先落库、再下发、然后 `continue`）
- `pkg/web/api/convo_basic.go:58` 的 `ChatToolResult` 嵌套对象形状与注释风格
- `pkg/web/api/handle_convo_test.go:451` 的 `ssePayloads` helper（按 `data: ` 前缀切分报文）
- `pkg/web/api/handle_platform.go:352` 的 `channelReplyError` 与 `FinishStream` 双层兜底模板

**Test scenarios:**
- 发生降级时，SSE 报文中出现一条带降级通知的消息，含原模型、原供应商、新模型、新供应商、原因、冷却剩余时间；该消息不含 `delta` 字段。
- 通知里的 `reason` 是类别码而非散文：402 降级为额度类类别码，429 限流为限流类别码，两者不相等（C2、R17、AE1）。
- 恢复时出现一条恢复通知消息，`kind` 为 `restored`。
- 冷却窗口内由备用服务（未切换）时，`kind` 为 `served_by_fallback`。
- 最终失败时，SSE 报文里出现一条带失败反馈的消息，其后才是结束消息与 `[DONE]`；断言前端可据此区分失败与正常结束（R20）。
- **失败反馈的 `code` 取值分两类**：上游失败取归一化类别码；链耗尽取 `chain_exhausted`（断言不是 `unknown`——链耗尽是「所有候选都没成」，与「不知道哪错了」对用户是两回事）。
- **非流式失败的文案查表**：非流式请求最终失败 → 响应体的 `message` 是文案表里的可读文案，不是 `http 402: ...` 这样的机器串。
- 降级场景下半截文本不进配对历史：断言该 user prompt 对应且仅对应一条 assistant 消息，内容为备用模型的完整答案、不含主模型的半截（R10、C4）。
- 降级场景下半截文本进原始记录：断言原始记录里能看到主模型的半截文本与备用模型的完整文本（两行，role 都是 assistant）。
- 用户侧保留半截：断言 SSE 报文里主模型的半截 delta 段与备用模型的完整 delta 段都在（R10、AE2）。
- **半截不出现在对外报文里**：断言降级通知那条 SSE 消息与最终响应体里都不含半截文本（它只进原始记录）。
- **非流式路径下发降级通知**：非流式请求发生降级 → 响应 JSON 的 `ChatMessage` 带降级通知字段（kind / 原因 / 冷却剩余时间）；未发生降级时该字段不存在（R17）。
- 未发生降级的正常请求，报文形态与改造前一致（不出现新增字段）。
- `translateLLMErrorToUser` 按类别码出文案：限流 → 限流文案；额度耗尽 → 额度文案；凭据无效 → 凭据文案；未识别 → 兜底文案。断言文案不再依赖上游错误文本（换一个上游 message 不影响文案）。
- 未配置候选时主模型失败 → SSE 报文含失败反馈消息，区别于正常结束的 `[DONE]`（R3 + R20）。

**Verification:** `go test ./pkg/web/api/...` 全绿；`make gen-apidoc` 产出的接口文档包含新增字段且无其它意外差异。

---

### U6. 频道侧降级通知与恢复通知

**Goal:** 让企微 / 飞书频道在降级与恢复时收到一条简短的用户可见提示，且不打断进行中的流式回复。

**Requirements:** R17, R18, R19, R20

**Origin flows:** F1、F2、F3（频道侧可见性）

**Dependencies:** U4, U5（频道侧的失败文案查 U5 落的「类别码 → 文案」表）

**Files:**
- Modify: `pkg/web/api/handle_platform.go`

**Approach:**
- 频道的事件循环（`handleStreamingReply` 与 `handleRegularReply`）识别降级 / 恢复通知事件：走 `Channel.Send` 发一条**简短**文本消息，形如「已切换至备用模型」。频道拿不到 R17 要求的全部六项事实，且独立消息的位置由平台决定，因此只发简短提示。
- 通知消息**不得**开启新的流：`StartStream` / `AppendStream` / `FinishStream` 的生命周期仍由 `handleStreamingReply` 一处拥有，通知走独立消息通道（既有 `channelReplyError` 同类思路）。
- 频道侧的失败反馈沿用既有形态：流式路径 `FinishStream(文案)` 失败时兜底到 `channelReplyError`，非流式路径走 `channelReplyError`。文案来源改为 U5 落地的按类别码查表。
- 通知在切换瞬间发出，即在备用模型的回复开始之前（R19 在 Web 成立；频道侧的位置由平台决定，见 Risks）。
- **频道侧的半截文本处置**：企微 WS 的 `AppendStream` 发送的是全量累积内容（`handle_platform.go:269`），因此气泡最终内容是「半截 + 完整」的拼接，落库的 `fullAnswer`（`:294`）同样含半截。频道侧保留这个拼接形态——回写已发出的流内容不是各平台都支持的能力。Web 与频道在这一点上形态不同，需在 Risks 中写明。

**Patterns to follow:**
- `pkg/web/api/handle_platform.go:228` 的错误分支（`FinishStream` 失败则 `channelReplyError` 兜底）
- `pkg/services/channels/registry.go` 的 `Channel` 接口（`Send` 与 `Reply` 的分工）

**Test scenarios:**
- 频道流式路径发生降级时，`Send` 被调用一次，文案是简短提示（含「备用模型」字样，不含完整六项事实）；且 `StartStream` / `FinishStream` 各只被调用一次（不新开流）。
- 频道恢复时 `Send` 被调用一次，文案说明已回到主模型。
- 频道非流式路径发生降级时同样发出通知（走回调通道）。
- 频道侧最终失败时，`FinishStream` 收到按类别码生成的文案；`FinishStream` 本身失败时兜底到 `channelReplyError`。
- 频道侧半截文本形态：断言落库的 `fullAnswer` 含半截与完整答案的拼接（与 Web 的差异）。

**Verification:** `go test ./pkg/web/api/...` 全绿；通知不改变既有 stream 的生命周期调用次数。

---

### U7. 组合根装配与文档

**Goal:** 在组合根构造候选链并注入到 Web 与频道两条链路，补齐配置样例与文档。

**Requirements:** R1, R3, R4, R16, R21

**Origin flows:** 无（装配）；F2 的前置状态由 R16 支撑（进程级单例、启动即回主模型）

**Dependencies:** U2, U3, U4, U5

**Files:**
- Modify: `pkg/web/api/api.go`
- Modify: `pkg/web/api/handle_convo.go`
- Modify: `pkg/web/api/handle_platform.go`
- Modify: `.env.example`
- Create: `docs/solutions/logic-errors/llm-upstream-error-flattened-to-string.md`
- Create: `docs/solutions/runtime-errors/sse-error-silently-drops-failure-feedback.md`

**Approach:**
- 在 `newapi`（`pkg/web/api/api.go:66`）构造候选链：读取配置里的候选链，**把已经构造好的 `a.llm` 实例作为候选 0** 传给持有者构造器（不另造一份主 client），按序构造每个备用 client（构造失败的槽位跳过而非退出进程），连同重试与冷却参数构造进程级状态持有者。
- **启动时把解析结果说出来**：用 `logger().Info` 打印最终生效的候选链（链长、每级的模型名与供应商名），并对两类静默失效各打一条 `logger().Warn`——「配置了第 N 级但更小编号缺失，整队从断点处失效」、「某级因 client 构造失败被跳过」。槽位内层键名是 `MORIGN_FALLBACK_<N>_APIKEY`、与主模型的 `API_KEY` 拼写不同，运维照主模型写法配会得到一条空链而不自知；这条日志是唯一的提示。
- **每个槽位的构造失败必须留日志**：备用 client 构造失败（不支持的 provider 等）时，除了跳过该槽位，还要打一条 `Warn` 说明是哪一级、什么原因。
- 持有者需跨四跳传到频道侧：`api` 结构新增字段 → `Strap`（`:117`）把它传给 `InitChannels`（`:199`）→ `InitChannels` 形参 → `channelHandler` 结构字段 → `AgentLoopConfig` 字段。`InitChannels` 的位置参数会因此增加到 6 个——这是把已有 client 一路传下去的既有代价，不额外重构 `InitChannels` 的签名形态。
- 候选链注入到 Web 侧 `AgentLoopConfig`（`handle_convo.go:142`）与频道侧 `AgentLoopConfig`（`handle_platform.go:212` 与 `:311`）。Web 与所有频道共享同一个持有者实例，保证冷却窗口与不可用标记在进程内一致（R16）。
- **非流式的降级 / 恢复通知回调在组合根这一层挂载**：`AgentLoopConfig` 上新增的回调（U4 定义）在三个构造点挂载——Web 非流式（`handle_convo.go:142` 的 `AgentLoopConfig`，回调把通知收进局部变量，最终进响应体的 `ChatMessage`）、频道流式（`handle_platform.go:212`）、频道非流式（`handle_platform.go:316`）。回调形状与既有的 `OnToolResult` 同形，挂在它旁边的位置。
- CLI（`main.go` 的 agent 子命令）不注入候选链，保持单模型——持有者为 nil 的路径。
- 无备用候选时，**仍然构造持有者**并注入 Web 与频道链路：持有者非 nil 但链长为 1 时仍要退避重试（R3），这是与 CLI 的 nil 路径语义不同的一档。
- **R21 不落地**：子 agent 机制未实现，本特性不改代码；只保证候选链为进程级单例，未来子 agent 复用同一实例。
- `.env.example` 补齐候选链的环境变量样例（注释形态），说明编号从 1 连续、缺槽即整队从断点处失效、以及 `APIKEY` 与主模型 `API_KEY` 的拼写差异。
- 按仓库约定（`CLAUDE.md`：问题复盘写入 `docs/solutions/`）补两篇复盘：上游错误被拍平成字符串导致失败性质不可判定；SSE 错误只 break 不下发导致前端无法区分失败与正常结束。两篇按既有 frontmatter 形状（`title` / `category` / `date` / `tags` / `issues` / `status` / `related`）写。

**Patterns to follow:**
- `pkg/web/api/api.go:101` 的 client 构造与 `:199` 的 `InitChannels` 调用
- `pkg/web/api/handle_platform.go:38` 的 `InitChannels` 签名与 `channelHandler` 结构
- `docs/solutions/logic-errors/anthropic-stopreason-lost-tool-calls-sse.md` 的 frontmatter 与正文结构

**Test scenarios:**
- 持有者候选 0 与 `api.llm` 是**同一个实例**（主模型不被重复构造）。
- Web 与频道共享同一个持有者实例：Web 侧触发降级后，频道侧在冷却窗口内不会回试主模型。
- 备用候选 client 构造失败（不支持的 provider）时，该槽位被跳过，进程不退出，其余候选仍可用。
- **启动日志说清楚了**：装配完成后日志里能看到最终生效的链长与每一级的模型名与供应商；「配了第 2 级但第 1 级缺失」与「某级构造失败被跳过」两种情况各有一条 `Warn`。
- 无备用候选时：Web 与频道链路仍走「退避重试最多 2 次后上报」，不切换、不产通知（与 nil 路径的「不重试」语义不同，AE7）。
- **三条链路的通知回调都已挂载**：Web 非流式、频道流式、频道非流式三处 `AgentLoopConfig` 都挂了降级 / 恢复通知回调，漏挂任何一处都会让该链路静默降级（用户看不到任何提示）。
- CLI 路径不受影响：`main.go` 的 agent 子命令不注入持有者，行为与改造前一致。

**Verification:** `make vet` 与 `make lint` 通过；`go test ./pkg/...` 全绿；`.env.example` 与实际读取的环境变量名一致。

---

## System-Wide Impact

- **Interaction graph:** `AgentLoop` 是唯一 LLM 出口，本计划只在其两个调用点接入编排；`handle_convo.go` 与 `handle_platform.go` 各自消费通知事件并按各自通道渲染，不重复实现降级逻辑；文案表统一在 `pkg/web/api` 一处，两侧 handler 查同一张表。
- **错误传播:** 上游 HTTP 错误不再被拍平为字符串，改为结构化错误；既有 `fmt.Errorf("%w")` 包装链不变，`errors.As` 可穿透。`translateLLMErrorToUser` 从字符串匹配改为按类别码查表。
- **State lifecycle risks:** 进程级状态只有主模型冷却截止时间、当前降级候选指针、不可用集合、链耗尽短冷却、epoch 五项，且全部在短临界区内读写；请求级状态（重试计数、本次调用的调用预算、当前候选序号）不共享，不会被并发请求串味。epoch 只在主模型冷却置位时递增，保护的是「过期的失败上报」不推翻更新的恢复状态；主模型的成功上报不受它约束，否则并发下自动回切会失效。进程重启回主模型（R16、AE11）。
- **API surface parity:** Web 走结构化字段、频道走简短文本消息——两条通道的**可见性语义等价、信息量不等价**（R17 的六项事实只在 Web 侧完整）。Web 的流式与非流式都下发降级通知（SSE 消息 / 响应体的可选字段），频道的流式与非流式都下发简短提示。R19 的顺序保证只在 Web 流式成立——非流式是一次性响应，没有「先后」可保证。
- **Integration coverage:** 单元测试覆盖决策表与协议形状；跨层场景（降级后历史重放、半截的落库边界、通知先于备用回答、多轮降级不误删前文）需要 U4 + U5 的组合验证，不能只靠各自的单元测试。
- **Unchanged invariants:** `llm.Client` 接口签名不变；`AgentLoopConfig.LLM` 字段与既有构造点语义不变（持有者非 nil 时以持有者为准，该字段仅为 CLI 与单元测试的 nil 路径保留）；`ChatMessage` 既有字段名与语义不变（仅新增可选字段）；`TurnStatus` 枚举不变——降级后成功的轮次仍是 `succeeded`，链耗尽仍是 `failed`；`docs/convo.yaml` 契约不变，无需 `make codegen`。

---

## Risks & Dependencies

| Risk | Mitigation |
|------|------------|
| 备用候选与主模型的工具调用协议不兼容，切换后工具调用失败 | 需求已假设协议兼容；跨供应商差异不在本特性范围。切换失败会表现为工具调用错误，用户可见 |
| **跨方言重放历史会被上游拒绝** | 主模型的 thinking 块在 Anthropic 需要签名（本仓的 `anthropicContentPart` 没有 `signature` 字段），原样重放会被 400 拒绝，第一个备用候选就「哑火」。本计划在跨供应商切换时清空历史中的 thinking（见「跨方言切换前清洗历史里的 thinking 块」）；但方言差异不止 thinking 一处——供应商新增字段、工具调用形态的细微差别仍可能触发 400，表现为「参数错误」这类对用户无信息量的文案 |
| 跨供应商降级会把会话与工具结果整段转发给第二个供应商，而当前需求集未约束供应商的数据保留与训练策略等级 | 已与作者确认本特性不做信任等级限制，作为已知风险记录在 Scope Boundaries 的 Deferred 段；跨供应商候选的部署需运维侧自行把关 |
| 降级重放会让备用模型基于同一份历史重新规划工具调用，产生与主模型不同的副作用 | 降级重放的是「发给模型的 `messages`」，不重放工具执行本身（工具执行在工具轮内完成）。但备用模型发起的新工具调用会照常执行——**工具授权只按用户角色判定，不区分是哪家供应商的模型发起的**（`pkg/services/tools/policy.go:104`），跨供应商降级等于把副作用工具的决策权交给第二个信任主体。本期不做能力隔离，仅记录在案；按候选设置能力档位列入 Deferred |
| OpenAI 的额度耗尽表现为 429 + `insufficient_quota`，若按字面状态码实现会漏判 | 失败分类按语义（额度类码表优先于状态码）；裸 429 在状态码兜底里直接归限流类，不落进「未识别」 |
| `envconfig` 的裸名 env var 回退可能让备用槽位之间互相串扰 | 槽位类型的内层字段不写 `envconfig` tag，内层无 `Alt` 就不触发裸名回退，各槽位只读 `MORIGN_FALLBACK_<N>_*`；`.env.example` 写明 `APIKEY` 与主模型 `API_KEY` 的拼写差异 |
| 流式已产出内容后降级，用户会看到「主模型半截 + 备用答案」同屏 | 需求已明确接受此表现（R10）。半截保留不回滚；Web 侧半截写原始记录不进配对历史，频道侧保留拼接形态 |
| **实时视图 ≠ 历史视图 ≠ 幂等重放文本** | Web 实时显示「半截 + 完整」（已下发的报文不回滚，R10），配对历史只有完整答案。本计划取「截断后统一」：降级后 `answer` 被截断，配对历史、轮次 `result`、corpus 日志都用不含半截的版本。这是 C4 裁定的直接后果，已在收敛表中声明；若验收不接受，退路是让轮次 `result` 与日志记录完整拼接文本，把不一致只收敛在配对历史一处 |
| **Web 与频道的半截形态不同** | Web 半截不进配对历史、只进原始记录；频道的气泡与落库都是「半截 + 完整」拼接（企微 `AppendStream` 发全量累积内容，无法回改已发内容）。同一降级事件在两条通道的历史形态不同，需在验收时确认可接受 |
| **频道通知的位置由平台决定，R19 的顺序保证在频道不成立** | 企微 WS 的 `Send` 是主动消息，会排在回复气泡之下；飞书 WS 的 `Send` 往 `chatID` 发消息，会掉出话题线程。频道侧只发简短提示（作者裁定），并在 U6 与本表写明形态差异；要保住线程归属需新增 `Channel` 接口能力，已列入 Deferred 段 |
| R6 的「超时」分支在 Web 流式链路上几乎不可达（流式请求无超时配置） | 按作者确认不扩范围修流式超时。本计划的实际生效失败类别是连接错误与 5xx；R6 表格保留超时行以备未来启用超时配置时生效 |
| 分类规则依赖上游错误码与状态码，供应商改文案或改码会失效 | 额度类判定以结构化错误码为主、状态码兜底、文本最后兜底；文本兜底只放在 Anthropic 的方言解析处，就近维护。每新增 provider 供应商需维护对应映射表 |
| 退避与重试会拉长请求时长，叠加在用户等待上 | 每候选重试上限与总调用预算闸门共同约束上界；退避单次上限 5s 且可配置 |
| **调用预算闸门约束的是调用次数，不是墙钟时长** | 每候选 3 次 × 链长 4 = 最多 12 次上游调用，单次退避上限 5s，最坏情况一个请求会拖到分钟级。闸门给的是上界而非时长承诺；若部署对响应时延敏感，需要另设整体超时（本计划不含） |
| 半截文本按「尾部截断」切分，前提是失败尝试是最后一次产出 | 这是 U4 串行推进候选的前提。若将来引入「并发试多个候选」这类降级方式，尾部截断不再成立，需要改成按候选分别记账 |
| 幂等重放的响应里没有降级通知 | 幂等命中走 `replyCached` 回放缓存答案，响应体不带降级通知字段——重复投递的那次请求看不到「本次由备用模型服务」的事实。降级事实仍留在首轮的服务端日志与原始记录里 |
| 额度耗尽按 10 分钟冷却，仍可能白试 | 额度通常按小时或按天刷新，60 秒后试探基本是白试；10 分钟是恢复速度与浪费程度的折中。服务商在错误里给出重置时间点的场景列入 Deferred 段 |
| 进程级持有者的状态在多实例部署下各实例独立判断 | 需求已假设单实例单租户部署；冷却与不可用标记只保存在进程内，多实例部署时各实例独立判断，不做一致性协调 |
| **单个请求就能把主模型打入进程级冷却，影响同一进程内的全部用户** | 冷却与降级状态是进程级、不按用户隔离的：一个请求触发额度耗尽或 5xx，冷却窗口内的**所有**请求都改由备用候选服务，会话内容被转发给第二个供应商。本计划已把「请求自身的问题」（400 类的请求格式错误与上下文超限）从「触发主模型冷却」里移除——它们不代表模型不可用。其余模型侧失败仍触发全局冷却；多租户部署需要按 owner 隔离冷却与降级状态，列入 Deferred |
| 链耗尽的 5 秒短冷却是全局快速失败，可被反复触发 | 触发前提是**所有**候选都失败，且窗口只有 5 秒；窗口内新请求快速失败而不是重走整条链（origin R15）。多租户部署下同样需要按 owner 隔离，列入 Deferred |
| 不可用标记的误报是永久的 | 401/403/404 不总是终态——网关侧 IP 封禁、供应商滚动发布导致的偶发 404、代理层误报 403，都会命中打标语义。一次误报即让该候选对全部用户永久停用，只能靠重启进程恢复。本期按 origin R23 保持永久语义，但打标时打 `Warn` 日志明示（运维据此判断是否重启） |
| 降级通知把供应商名、模型名与冷却剩余秒数下发给客户端 | R17 要求通知含六项事实，其中四项是内部拓扑信息。`/api/chat` 在默认配置下无鉴权（`AuthRequired` 默认 false），匿名调用者可据此推断「系统现在在用哪个供应商、额度是否耗尽」。若部署对信息暴露敏感，可裁剪 `modelFallback` 字段为「是否已降级 + 类别码」，供应商名只进服务端日志 |
| 单次模型调用的上游调用量放大到最多 3×链长，且失败尝试的 usage 不落库 | 成本归集见 Deferred 段（失败尝试没有终止事件，usage 静默丢失），因此「降级链额外花了多少钱」目前无法回答。滥用面受 R22 的单次调用预算闸门约束；`/api/chat` 的 per-IP 限流键信任客户端可伪造的 `X-Forwarded-For`（`pkg/web/api/api.go:167` 的既有实现），会放大这一面 |
| 前端未上线时，本特性对终端用户近乎无感 | 后端已下发 `modelFallback` 与 `error` 字段，但旧前端会忽略新增的可选字段——用户看到的仍是「一段空回答 + 正常收尾」，与改造前无差别。跨仓库改造见 Deferred 段；在此之前本特性只对运维侧（启动日志与状态日志）可见 |

**Dependencies:** 全部为仓库内实现，无外部服务依赖。子 agent 机制（`docs/plans/2026-09-15-001-feat-web-subagent-mechanism-plan.md`）不落地，R21 不可验收，但本特性也不为其做代码改动。

---

## Open Questions

### Resolved During Planning

- 结构化错误是否携带上游响应体原文：不携带，只留状态码与结构化错误码（作者确认）。完整 body 留在日志侧。
- 跨供应商降级是否要求候选声明同信任等级：不要求，仅记录风险（作者确认）。
- 流式已产出部分文本后失败时的重试与去重行为：不重试同一候选，直接进入降级路径（作者确认）。
- 未配置备用候选的部署是否也生效退避重试：生效，重试最多 2 次并补齐 SSE 失败反馈（作者确认，需求 R3 当前口径）。
- 429 是否区分「额度耗尽」与「临时限流」：重试维度统一（一律立即降级），但分类上仍区分二者，用于原因文案与冷却时长选择（作者确认）。
- 是否扩范围修复流式请求超时：不修，保持原边界（作者确认）。
- 配置期缺凭据的槽位怎么处理：整队从断点处失效——缺槽即该级及其后都不生效（作者确认）。origin 的 AE5 相应改读为运行时凭据无效被标记后跳过（收敛表 C6）。
- 半截文本的落库位置：写原始记录，不进配对历史（作者确认）。
- 额度耗尽的主模型多久再试一次：默认 10 分钟的长冷却，不永久打标，保留自动回切的可能（作者确认）。
- 频道侧降级通知的信息量：只发简短提示，不补齐六项事实（作者确认）。
- Web 非流式路径是否下发降级通知：下发。R17 的「必须发出」是无条件要求，非流式的下发通道是响应体的可选字段，不因「没有增量通道」豁免（评审发现的计划内部矛盾，按 R17 收敛）。
- 半截文本的切分归属：agent 在降级 / 失败事件里携带「本次尝试已产出的文本」，消费方按其长度从自己缓冲的尾部截断。agent 层不持有 `answer`（web 层才有），由 agent 记录「起点偏移」在代码上不成立（评审发现的可行性缺陷）。
- 客户端取消是否走降级：不走，是 R6 的唯一例外（C7）。
- 主模型是否参与不可用打标：不参与（C8）。
- 哪些失败给主模型设冷却窗口：只有模型侧不可用的失败，400 类不设（C9）。
- 调用预算闸门按单请求还是单次调用：按**单次模型调用**，不跨 agent 轮次（C10）。
- 没有备用候选时要不要设冷却：不设（C11）——没有承接方，冷却只会变成全体用户的快速失败。
- 链耗尽与冷却期快速失败用什么失败码：链路级码 `chain_exhausted`，与上游类别码分开。
- epoch 什么时候递增、哪些上报受它保护：只在主模型冷却置位时递增；失败上报受保护，主模型的成功上报不受保护。
- 冷却窗口内用哪个备用候选：以「当前降级候选指针」为起点（最近一次实际服务的候选），而不是链首。
- 降级 / 恢复 / 失败三类事件的协议形状：见「对外协议形状」，后端先定，前端改造在另一仓库（Deferred 段）。
- 候选链最大级数：3 级备用（编译期常量）。
- 退避与冷却默认值：每候选重试 2 次、退避基数 500ms、倍数 2、单次上限 5s、主模型短冷却 60s、额度长冷却 600s、链耗尽短冷却 5s。

### Deferred to Implementation

- 备用槽位 envconfig 字段 tag 的最终拼写：需在实现时验证裸名回退确实不发生，并把结论固化到 `pkg/settings/config_test.go`；`.env.example` 的最终写法同步确定。
- Anthropic 「credit balance is too low」的文本兜底匹配串的具体形态：实现时按上游实际文案确定，并留出升级为结构化码的空间。
- `Retry-After` 超过单次退避上限时的处理细节：是直接换候选还是截断等待，实现时按实测延迟确定。
- 非流式通知回调的确切名字与签名：实现时与既有的 `OnToolResult` 保持同形即可，最终命名由实现者定。

### 待作者裁定（评审发现，涉及 origin 措辞，本计划未自行改动）

- **冷却窗口内每个请求都发一条降级通知**：origin R17 的字面要求是「凡本次请求实际由非主候选服务的……都必须发出一次降级通知」，字面实现下额度耗尽（10 分钟冷却）会让每个请求都带一条通知。可选做法：状态转换（切换发生 / 恢复发生）必发，窗口内的重复服务只更新一个可查询状态（带 `changed: false` 之类的标识），由前端决定是否重复呈现——这需要把 R17 的措辞从「必须发出一次」改成「必须反映当前服务方」。本计划按字面实现（R17 是 origin 的硬要求），是否改口径请作者定。
- **确定性失败是否值得重试**：origin R6 的表让 400/401/403/404 也先退避重试 2 次再换候选，而这些失败与请求状态无关（同一凭据、同一模型名、同一份历史再试一次结果相同），两次退避约 1.5 秒纯等待。可选做法：只有 5xx / 网络错误 / 过载走退避重试，确定性失败直接换候选。本计划按 origin 的表实现，改口径需作者定。

### 口径说明（供实现者与评审对照）

- R22 的「重试次数 × 链长」按「每候选尝试预算 × 链长」实现（收敛表 C5）。取字面 `MaxRetries × 链长` 会在只配主模型时把 R3 要求的「退避重试最多 2 次」压成 1 次，与 R3 冲突；若评审认为应取更严的字面口径，需同步修改 R3。
- origin 的 AE5 与 R4 冲突，取 R4（收敛表 C6）。若评审认为 AE5 应按字面成立，则需把槽位有效性放宽为「模型名非空即入链」，并同步改写 U2 的前缀截断逻辑与 R4。
- **「链长」的口径**：全文的「链长」= 主模型 + 备用候选总数（候选 0 恒为主模型）。「没有备用候选」= 链长为 1，而不是 0——候选 0 永远是主模型，空链这种状态不存在。U2 的槽位前缀截断产出的是**备用候选数**，U3 的预算闸门用的是**链长**，两者差一个主模型，实现时不要混用。
- **Web 非流式路径的降级通知**：R17 的「必须发出」在非流式路径同样成立，下发通道是响应体的可选字段；不因「非流式没有增量通道」而豁免。频道的非流式路径同样下发（简短提示）。
- **客户端取消是 R6 的唯一例外**（收敛表 C7）：不重试、不降级、不打标。R6 原文「不存在不降级的失败分支」按此口径读。
- **主模型不参与不可用打标**（收敛表 C8）：主模型失败只置冷却窗口，冷却到期后仍会被再试。
- **「主模型冷却」的触发范围**（收敛表 C9）：只在模型侧不可用的失败上生效；400 类的请求自身错误不触发冷却。若评审认为应按 R12 的字面口径「每次降级都设冷却」，需把决策表里两行 400 的冷却列改回「短冷却 60 秒」，并接受跨租户影响。
- **调用预算闸门的作用域**（收敛表 C10）：按「一次模型调用（一个 agent 轮次）」计数，不跨轮次、不跨请求累计。若评审认为应按 R22 的字面口径（整请求累计），正常的多轮工具对话会在第 4 轮左右被判预算耗尽——要么把闸门值同步放大到 `每候选尝试预算 × 链长 × 工具轮数上限`，要么接受 SC3 失效。
- **无备用候选时的冷却**（收敛表 C11）：链长为 1 的部署不设主模型冷却、也不设链耗尽短冷却。若评审认为应按 R12/R15 的字面口径，需接受「一个请求失败 → 5 秒内全体用户快速失败」这个后果。

---

## Documentation / Operational Notes

- 候选链的环境变量命名与字段语义在实现阶段确定后，补进 `.env.example` 与本文档。注意 `MORIGN_FALLBACK_<N>_APIKEY` 与主模型的 `MORIGN_INTERACT_API_KEY` 拼写不同。
- 本计划入库 `docs/plans/`；`docs/brainstorms/` 与 `todos/` 在本仓库被 gitignore，不作为交付产物。
- 提交前执行 `make vet` 与 `make lint`；`llm` / `agent` / `web/api` / `settings` 四个包需手工 `go test`（无 make target）。
- 部署提醒：候选链跨供应商切换会把会话内容转发给第二个供应商，启用前需确认该供应商的数据保留策略；冷却与降级状态是进程级、不分用户的，多租户部署下请先评估这一影响（见 Risks）。
- 复盘文档：`docs/solutions/logic-errors/llm-upstream-error-flattened-to-string.md`、`docs/solutions/runtime-errors/sse-error-silently-drops-failure-feedback.md`。

---

## Sources & References

- **Origin document:** [docs/plans/2026-12-06-001-feat-model-fallback-requirements.md](docs/plans/2026-12-06-001-feat-model-fallback-requirements.md)
- Related plans: `docs/plans/2026-09-15-001-feat-web-subagent-mechanism-plan.md`（子 agent，R21 依赖）、`docs/plans/2026-11-13-001-fix-mcp-tool-call-cancel-and-timeout-plan.md`（超时配置的修正先例）
- Related solutions: `docs/solutions/logic-errors/mcp-tool-call-context-canceled-masquerades-as-tool-failure.md`、`docs/solutions/logic-errors/anthropic-stopreason-lost-tool-calls-sse.md`、`docs/solutions/logic-errors/anthropic-usage-not-persisted.md`、`docs/solutions/runtime-errors/streaming-reply-multiple-startstream.md`、`docs/solutions/logic-errors/executeToolCallLoop-deduplication.md`、`docs/solutions/logic-errors/wecom-http-missing-dedup.md`
- Related code: `pkg/services/agent/agent_loop.go`、`pkg/services/llm/openai.go`、`pkg/services/llm/anthropic.go`、`pkg/services/llm/event.go`、`pkg/settings/config.go`、`pkg/web/api/handle_convo.go`、`pkg/web/api/handle_platform.go`、`pkg/web/api/api.go`、`pkg/services/stores/llm.go`、`pkg/services/stores/event_adapter.go`
- External docs: https://platform.openai.com/docs/guides/error-codes/api-errors 、https://platform.openai.com/docs/guides/rate-limits 、https://platform.claude.com/docs/en/api/errors 、https://openrouter.ai/docs/api-reference/errors 、https://github.com/tmc/langchaingo （`llms/errors_mapper.go`）
